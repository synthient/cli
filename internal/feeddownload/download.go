package feeddownload

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/dustin/go-humanize"
	"github.com/synthient/cli/internal/feed"
	"github.com/synthient/cli/internal/output"
	"github.com/synthient/cli/internal/utils"
	"github.com/synthient/synthient-go"
)

// bufferSize is the size of both the copy buffer and the buffered file writer.
const bufferSize = 1 << 20

type Options struct {
	Client   *synthient.Client
	Stream   feed.Stream
	Snapshot string
	Filename string
	Force    bool
	Verify   bool
	Quiet    bool
	Out      *os.File
}

type Result struct {
	Size     int64
	Checksum string
	Duration time.Duration
	Meta     synthient.ExportMeta
}

type downloadResult struct {
	Result Result
	Err    error
}

// metaFetch is the snapshot metadata request, which runs alongside the
// download. done is closed once meta and err are set; size is readable at any
// time and stays zero until the metadata arrives.
type metaFetch struct {
	done chan struct{}
	meta synthient.ExportMeta
	err  error
	size atomic.Int64
}

// ready reports whether the metadata request has finished.
func (m *metaFetch) ready() bool {
	if m == nil {
		return false
	}
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// total returns the snapshot size, or zero while it is unknown.
func (m *metaFetch) total() int64 {
	if m == nil {
		return 0
	}
	return m.size.Load()
}

func Run(opts Options) (Result, error) {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	err := validateTarget(opts)
	if err != nil {
		return Result{}, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	interactive := !opts.Quiet && term.IsTerminal(opts.Out.Fd())
	var meta *metaFetch
	if opts.Verify || interactive {
		meta = fetchMeta(ctx, cancel, opts)
	}

	start := time.Now()
	var progress atomic.Int64
	done := make(chan downloadResult, 1)
	go func() {
		result, err := downloadSnapshot(ctx, opts, &progress, meta)
		result.Duration = time.Since(start)
		done <- downloadResult{Result: result, Err: err}
	}()

	if opts.Quiet {
		result := <-done
		return result.Result, result.Err
	}

	if !interactive {
		result := <-done
		if result.Err != nil {
			return Result{}, result.Err
		}
		writeResult(opts.Out, output.NewStyles(opts.Out), opts, result.Result)
		return result.Result, nil
	}

	renderer := newProgressRenderer(opts, output.NewStyles(opts.Out), meta, &progress, start)
	return renderer.run(opts, done)
}

// validateTarget checks the output file before any request is made.
func validateTarget(opts Options) error {
	if !strings.HasSuffix(opts.Filename, ".parquet") {
		return fmt.Errorf("file must have a .parquet extension")
	}
	_, err := os.Stat(opts.Filename)
	if err == nil && !opts.Force {
		return fmt.Errorf("file exists already")
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// fetchMeta starts the metadata request in the background. When verification
// is on, a failed request cancels the download, which cannot succeed without
// the checksum.
func fetchMeta(ctx context.Context, cancel context.CancelFunc, opts Options) *metaFetch {
	m := &metaFetch{done: make(chan struct{})}
	go func() {
		meta, err := opts.Stream.Feed(opts.Client).ExportMeta(ctx, opts.Snapshot)
		if err == nil {
			m.meta = *meta
			m.size.Store(meta.Size)
		} else {
			m.err = err
		}
		close(m.done)
		if err != nil && opts.Verify {
			cancel()
		}
	}()
	return m
}

func metaError(err error) error {
	return fmt.Errorf("getting feed snapshot metadata: %w", err)
}

// countingWriter publishes the number of bytes written so the progress
// renderer can read it without touching the file system.
type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// downloadSnapshot streams the snapshot into a .part file, hashing it on the
// way when verification is on, and moves it into place only once the
// checksum matches.
func downloadSnapshot(ctx context.Context, opts Options, progress *atomic.Int64, meta *metaFetch) (Result, error) {
	// A failed metadata request cancels ctx when verifying; report that
	// failure rather than the cancellation it caused.
	fail := func(err error) (Result, error) {
		if opts.Verify && ctx.Err() != nil && meta.ready() && meta.err != nil {
			return Result{}, metaError(meta.err)
		}
		return Result{}, err
	}

	r, err := opts.Stream.Feed(opts.Client).Download(ctx, opts.Snapshot)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = r.Close() }()

	tmp := opts.Filename + ".part"
	_ = os.Remove(tmp)
	file, err := os.Create(tmp)
	if err != nil {
		return Result{}, fmt.Errorf("creating file: %w", err)
	}

	bw := bufio.NewWriterSize(file, bufferSize)
	// countingWriter and io.MultiWriter do not implement io.ReaderFrom, so
	// io.CopyBuffer uses our 1 MiB buffer instead of handing the copy to
	// bufio.Writer.ReadFrom and os.File.ReadFrom's 32 KiB loop.
	var dst io.Writer = countingWriter{w: bw, n: progress}
	var sum hash.Hash
	if opts.Verify {
		sum = sha256.New()
		dst = io.MultiWriter(dst, sum)
	}

	size, copyErr := io.CopyBuffer(dst, r, make([]byte, bufferSize))
	flushErr := bw.Flush()
	closeErr := file.Close()
	switch {
	case copyErr != nil:
		_ = os.Remove(tmp)
		return fail(fmt.Errorf("writing snapshot: %w", copyErr))
	case flushErr != nil:
		_ = os.Remove(tmp)
		return Result{}, fmt.Errorf("writing snapshot: %w", flushErr)
	case closeErr != nil:
		_ = os.Remove(tmp)
		return Result{}, fmt.Errorf("closing snapshot file: %w", closeErr)
	}

	result := Result{Size: size}
	if opts.Verify {
		<-meta.done
		if meta.err != nil {
			_ = os.Remove(tmp)
			return Result{}, metaError(meta.err)
		}
		checksum := hex.EncodeToString(sum.Sum(nil))
		if checksum != meta.meta.Checksum {
			_ = os.Remove(tmp)
			return Result{}, fmt.Errorf("checksum verification failed: expected %s, got %s", meta.meta.Checksum, checksum)
		}
		result.Checksum = checksum
	}
	if meta.ready() && meta.err == nil {
		result.Meta = meta.meta
	}

	if opts.Force {
		_ = os.Remove(opts.Filename)
	}
	err = os.Rename(tmp, opts.Filename)
	if err != nil {
		_ = os.Remove(tmp)
		return Result{}, fmt.Errorf("moving snapshot into place: %w", err)
	}
	return result, nil
}

func writeResult(out *os.File, styles output.Styles, opts Options, result Result) {
	if opts.Verify {
		output.Info(out, styles, fmt.Sprintf("Checksum: %s", result.Checksum))
	}
	output.Done(
		out,
		styles,
		fmt.Sprintf("Downloaded %s (%s, %s)", opts.Filename, humanize.Bytes(uint64(result.Size)), utils.FormatDuration(result.Duration)),
	)
}

// frameLines is the number of lines in a progress frame: the title and six
// rows.
const frameLines = 7

// clearFrame moves the cursor from the end of a frame to its first line,
// erasing each line on the way. It moves up one line fewer than the frame has,
// so the line above the frame survives.
var clearFrame = strings.Repeat("\r\033[2K\033[1A", frameLines-1) + "\r\033[2K"

var spinner = []string{"◒", "◐", "◓", "◑"}

type progressRenderer struct {
	out      io.Writer
	styles   output.Styles
	meta     *metaFetch
	progress *atomic.Int64
	start    time.Time
	started  bool

	// Rendered once: the title for each spinner frame, the static rows, and
	// the label prefixes of the rows that change.
	titles   []string
	static   string
	progLbl  string
	sizeLbl  string
	rateLbl  string
	elapsLbl string
	buf      strings.Builder
}

func newProgressRenderer(opts Options, styles output.Styles, meta *metaFetch, progress *atomic.Int64, start time.Time) *progressRenderer {
	r := &progressRenderer{
		out:      opts.Out,
		styles:   styles,
		meta:     meta,
		progress: progress,
		start:    start,
	}
	title := styles.Frame.Render("◆") + "  " + styles.Title.Render(fmt.Sprintf(`Downloading "%s"`, opts.Filename)) + " "
	for _, frame := range spinner {
		r.titles = append(r.titles, title+styles.Frame.Render(frame)+"\n")
	}
	r.static = r.label("│", "Stream") + styles.Warm.Render(opts.Stream.Name) + "\n" +
		r.label("│", "Snapshot") + styles.Key.Render(opts.Snapshot) + "\n"
	r.progLbl = r.label("│", "Progress")
	r.sizeLbl = r.label("│", "Size")
	r.rateLbl = r.label("│", "Rate")
	r.elapsLbl = r.label("└", "Elapsed")
	return r
}

func (r *progressRenderer) label(connector string, name string) string {
	return r.styles.Frame.Render(connector) + "  " + output.PadRight(r.styles.Key.Render(name+":"), 9) + " "
}

func (r *progressRenderer) run(opts Options, done <-chan downloadResult) (Result, error) {
	var (
		prevSize   int64
		prevTime   = time.Now()
		smoothBps  float64
		halfLife   = 6 * time.Second
		frameIndex int
	)

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			downloadSize := r.progress.Load()
			now := time.Now()

			dt := now.Sub(prevTime)
			if dt > 0 {
				delta := max(downloadSize-prevSize, 0)
				instBps := float64(delta) / dt.Seconds()
				alpha := 1 - math.Exp(-float64(dt)/float64(halfLife))
				if smoothBps == 0 {
					smoothBps = instBps
				} else {
					smoothBps += alpha * (instBps - smoothBps)
				}
			}
			prevSize = downloadSize
			prevTime = now

			r.render(downloadSize, smoothBps, frameIndex)
			frameIndex = (frameIndex + 1) % len(spinner)

		case result := <-done:
			r.clear()
			if result.Err != nil {
				return Result{}, result.Err
			}
			writeResult(opts.Out, r.styles, opts, result.Result)
			return result.Result, nil
		}
	}
}

// render draws one frame with a single write.
func (r *progressRenderer) render(downloadSize int64, smoothBps float64, frame int) {
	total := r.meta.total()
	b := &r.buf
	b.Reset()
	if r.started {
		b.WriteString(clearFrame)
	} else {
		b.WriteByte('\n')
		r.started = true
	}
	b.WriteString(r.titles[frame%len(r.titles)])
	b.WriteString(r.static)

	b.WriteString(r.progLbl)
	b.WriteString(r.bar(downloadSize, total))
	b.WriteByte(' ')
	b.WriteString(r.styles.Num.Render(percentLabel(downloadSize, total)))
	b.WriteByte('\n')

	b.WriteString(r.sizeLbl)
	b.WriteString(r.styles.Secondary.Render(sizeLabel(downloadSize, total)))
	b.WriteByte('\n')

	b.WriteString(r.rateLbl)
	b.WriteString(r.styles.Num.Render(humanize.Bytes(uint64(smoothBps)) + "/s"))
	b.WriteByte('\n')

	b.WriteString(r.elapsLbl)
	b.WriteString(r.styles.Value.Render(utils.FormatDuration(time.Since(r.start))))
	_, _ = io.WriteString(r.out, b.String())
}

func (r *progressRenderer) clear() {
	if !r.started {
		return
	}
	_, _ = io.WriteString(r.out, clearFrame)
}

func (r *progressRenderer) bar(downloadSize int64, total int64) string {
	width := 28
	if total <= 0 {
		return r.styles.Frame.Render(strings.Repeat("━", width))
	}
	progress := min(1, max(0, float64(downloadSize)/float64(total)))
	filled := int(math.Round(progress * float64(width)))
	if downloadSize > 0 && filled == 0 {
		filled = 1
	}
	if filled > width {
		filled = width
	}
	return r.styles.Success.Render(strings.Repeat("█", filled)) + r.styles.Muted.Render(strings.Repeat("░", width-filled))
}

func percentLabel(downloadSize int64, total int64) string {
	if total <= 0 {
		return ""
	}
	progress := min(1, max(0, float64(downloadSize)/float64(total)))
	return fmt.Sprintf("%5.1f%%", progress*100)
}

func sizeLabel(downloadSize int64, total int64) string {
	if total <= 0 {
		return humanize.Bytes(uint64(downloadSize))
	}
	return fmt.Sprintf("%s / %s", humanize.Bytes(uint64(downloadSize)), humanize.Bytes(uint64(total)))
}
