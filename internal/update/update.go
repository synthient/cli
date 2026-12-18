// Package update implements a non-blocking notifier that lets the user know
// when a newer release of the CLI is available on GitHub. The latest version is
// fetched at most once per day and cached alongside the config so normal
// commands never pay a network cost, and the process never waits on GitHub
// before exiting.
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/synthient/cli/internal/conf"
	"github.com/synthient/cli/internal/options"
	"github.com/synthient/cli/internal/output"
)

const (
	releasesURL   = "https://api.github.com/repos/synthient/cli/releases/latest"
	checkInterval = 24 * time.Hour
	cacheFileName = "update_check.json"
	fetchTimeout  = 3 * time.Second
)

// skipCommands are commands (matched against the invoked command and its
// ancestors) that never trigger an update check: long-running or
// machine-facing commands, shell completion, and help.
var skipCommands = map[string]bool{
	"mcp":                           true,
	"stream":                        true,
	"completion":                    true,
	"help":                          true,
	cobra.ShellCompRequestCmd:       true,
	cobra.ShellCompNoDescRequestCmd: true,
}

// Hooks overridden in tests.
var (
	fetchLatestFn    = fetchLatest
	readFile         = os.ReadFile
	isDevBuild       = func() bool { return strings.Contains(os.Args[0], "go-build") }
	stderrIsTerminal = func() bool { return term.IsTerminal(os.Stderr.Fd()) }
	noticeOut        = func() *os.File { return os.Stderr }
)

type cache struct {
	CheckedAt     time.Time `json:"checked_at"`
	LatestVersion string    `json:"latest_version"`
}

// check holds the state of one update check for the current process.
type check struct {
	// cached is the latest version known from the cache file, fresh or stale.
	cached string
	// fetched receives the latest version once a background fetch succeeds.
	// It is nil when the cache was fresh and no fetch was started.
	fetched chan string
	// done is closed when the background fetch goroutine exits.
	done chan struct{}
}

var (
	mu      sync.Mutex
	current *check
)

// StartIfEnabled begins an update check for cmd. It must run after flag
// parsing (from a PersistentPreRun) so --quiet and --config are honored. It
// reads the cache once and only reaches the network when the cache is missing
// or stale; it never blocks.
func StartIfEnabled(cmd *cobra.Command) {
	if !enabled() || skipped(cmd) {
		return
	}
	start(cachePath())
}

// Notify prints an upgrade notice to stderr if a newer version than current is
// known. It never waits: a background fetch that finished while the command ran
// is used, otherwise the cached version (if any) is.
func Notify(current string) {
	c := active()
	if c == nil {
		return
	}

	latest := c.cached
	select {
	case v := <-c.fetched: // nil channel when no fetch was started: never ready
		latest = v
	default:
	}
	if latest == "" || compare(latest, current) <= 0 {
		return
	}
	printNotice(noticeOut(), current, latest)
}

func start(path string) *check {
	c := &check{done: make(chan struct{})}
	cached, err := readCache(path)
	if err == nil {
		c.cached = cached.LatestVersion
	}
	if err == nil && time.Since(cached.CheckedAt) < checkInterval {
		close(c.done)
		setActive(c)
		return c
	}

	c.fetched = make(chan string, 1)
	fetch := fetchLatestFn
	go func() {
		defer close(c.done)
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		latest, err := fetch(ctx)
		if err != nil || latest == "" {
			return // network issues should never disrupt the command
		}
		_ = writeCache(path, cache{CheckedAt: time.Now(), LatestVersion: latest})
		c.fetched <- latest
	}()
	setActive(c)
	return c
}

func setActive(c *check) {
	mu.Lock()
	current = c
	mu.Unlock()
}

func active() *check {
	mu.Lock()
	defer mu.Unlock()
	return current
}

func printNotice(out *os.File, current, latest string) {
	styles := output.NewStyles(out)
	output.WriteLine(out, "")
	output.WriteLine(out, fmt.Sprintf(
		"%s  %s %s %s %s",
		styles.Warning.Render("▲"),
		styles.Value.Render("Update available"),
		styles.Muted.Render(current),
		styles.Muted.Render("→"),
		styles.Accent.Render(latest),
	))
	hint := "Download the latest release from https://github.com/synthient/cli/releases/latest"
	exe, err := os.Executable()
	if err == nil && strings.HasPrefix(exe, "/opt/homebrew/") {
		hint = "Run `brew upgrade synthient` to update."
	}
	output.WriteLine(out, fmt.Sprintf("   %s", styles.Muted.Render(hint)))
}

// skipped reports whether cmd (or one of its ancestors) opts out of the check,
// or whether only the version is being printed.
func skipped(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	if f := cmd.Flags().Lookup("version"); f != nil && f.Changed {
		return true
	}
	for c := cmd; c != nil; c = c.Parent() {
		if skipCommands[c.Name()] {
			return true
		}
	}
	return false
}

// enabled reports whether the notifier should run. It stays out of the way of
// scripts, piped output, quiet mode, and local development builds.
func enabled() bool {
	if options.Quiet {
		return false
	}
	if os.Getenv("SYNTHIENT_NO_UPDATE_CHECK") != "" {
		return false
	}
	if isDevBuild() {
		return false // running via `go run` or `go test`
	}
	return stderrIsTerminal()
}

func fetchLatest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return "", fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", "synthient-cli")
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	var body struct {
		TagName string `json:"tag_name"`
	}
	err = json.NewDecoder(resp.Body).Decode(&body)
	if err != nil {
		return "", fmt.Errorf("decoding response: %w", err)
	}
	return body.TagName, nil
}

func cachePath() string {
	return filepath.Join(filepath.Dir(conf.Path()), cacheFileName)
}

func readCache(path string) (cache, error) {
	bin, err := readFile(path)
	if err != nil {
		return cache{}, fmt.Errorf("reading cache: %w", err)
	}
	var c cache
	err = json.Unmarshal(bin, &c)
	if err != nil {
		return cache{}, fmt.Errorf("parsing cache: %w", err)
	}
	return c, nil
}

// writeCache writes the cache atomically (temp file + rename) so concurrent
// CLI invocations never observe or leave behind a partially written file.
func writeCache(path string, c cache) error {
	bin, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshaling cache: %w", err)
	}
	dir := filepath.Dir(path)
	err = os.MkdirAll(dir, 0o755)
	if err != nil {
		return fmt.Errorf("creating cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, cacheFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp cache: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after a successful rename

	_, err = tmp.Write(bin)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp cache: %w", err)
	}
	err = tmp.Chmod(0o644)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting cache permissions: %w", err)
	}
	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("closing temp cache: %w", err)
	}
	err = os.Rename(tmpName, path)
	if err != nil {
		return fmt.Errorf("replacing cache: %w", err)
	}
	return nil
}

// compare returns 1 if a is a newer version than b, -1 if older, and 0 if
// equal. Pre-release and build suffixes are ignored.
func compare(a, b string) int {
	as := parseSemver(a)
	bs := parseSemver(b)
	for i := range as {
		if as[i] == bs[i] {
			continue
		}
		if as[i] > bs[i] {
			return 1
		}
		return -1
	}
	return 0
}

func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	cut := strings.IndexAny(v, "-+")
	if cut != -1 {
		v = v[:cut]
	}

	var out [3]int
	parts := strings.Split(v, ".")
	for i := 0; i < len(out) && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return [3]int{}
		}
		out[i] = n
	}
	return out
}
