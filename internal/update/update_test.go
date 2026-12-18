package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/synthient/cli/internal/options"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.6.2", "v1.6.1", 1},
		{"v1.7.0", "v1.6.9", 1},
		{"v2.0.0", "v1.9.9", 1},
		{"v1.6.1", "v1.6.1", 0},
		{"1.6.1", "v1.6.1", 0},
		{"v1.6.0", "v1.6.1", -1},
		{"v1.6.1-rc.1", "v1.6.1", 0},
		{"v1.6.2-rc.1", "v1.6.1", 1},
	}
	for _, c := range cases {
		got := compare(c.a, c.b)
		if got != c.want {
			t.Errorf("compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// setup isolates the package's globals and hooks for one test and points the
// cache at a temp dir. It returns the cache path.
func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	prevConfig, prevQuiet := options.ConfigPath, options.Quiet
	prevFetch, prevRead := fetchLatestFn, readFile
	prevDev, prevTerm, prevOut := isDevBuild, stderrIsTerminal, noticeOut
	t.Cleanup(func() {
		options.ConfigPath, options.Quiet = prevConfig, prevQuiet
		fetchLatestFn, readFile = prevFetch, prevRead
		isDevBuild, stderrIsTerminal, noticeOut = prevDev, prevTerm, prevOut
		setActive(nil)
	})

	options.ConfigPath = filepath.Join(dir, "config.toml")
	options.Quiet = false
	isDevBuild = func() bool { return false }
	stderrIsTerminal = func() bool { return true }
	fetchLatestFn = func(context.Context) (string, error) {
		t.Error("unexpected fetch")
		return "", errors.New("unexpected fetch")
	}
	t.Setenv("SYNTHIENT_NO_UPDATE_CHECK", "")
	setActive(nil)

	out, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	noticeOut = func() *os.File { return out }

	return cachePath()
}

func notice(t *testing.T) string {
	t.Helper()
	bin, err := os.ReadFile(noticeOut().Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(bin)
}

func countReads(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	readFile = func(name string) ([]byte, error) {
		n.Add(1)
		return os.ReadFile(name)
	}
	return &n
}

func TestFreshCacheSkipsFetchAndReadsOnce(t *testing.T) {
	path := setup(t)
	err := writeCache(path, cache{CheckedAt: time.Now(), LatestVersion: "v9.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	reads := countReads(t)
	var fetches atomic.Int32
	fetchLatestFn = func(context.Context) (string, error) {
		fetches.Add(1)
		return "v9.9.9", nil
	}

	c := start(path)
	<-c.done
	Notify("v1.0.0")

	if got := fetches.Load(); got != 0 {
		t.Errorf("fetches = %d, want 0 for a fresh cache", got)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("cache reads = %d, want 1", got)
	}
	if got := notice(t); !strings.Contains(got, "v9.0.0") {
		t.Errorf("notice = %q, want it to mention cached v9.0.0", got)
	}
}

func TestNotifyIsNonBlocking(t *testing.T) {
	path := setup(t)
	release := make(chan struct{})
	fetchLatestFn = func(ctx context.Context) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", errors.New("released")
	}
	c := start(path)
	t.Cleanup(func() {
		close(release)
		<-c.done
	})

	began := time.Now()
	Notify("v1.0.0")
	if elapsed := time.Since(began); elapsed > 10*time.Millisecond {
		t.Errorf("Notify took %s while fetch was pending, want < 10ms", elapsed)
	}
	if got := notice(t); got != "" {
		t.Errorf("notice = %q, want none without a known newer version", got)
	}
}

func TestStaleCacheUsedWhileFetchPending(t *testing.T) {
	path := setup(t)
	err := writeCache(path, cache{CheckedAt: time.Now().Add(-48 * time.Hour), LatestVersion: "v2.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	reads := countReads(t)
	release := make(chan struct{})
	fetchLatestFn = func(ctx context.Context) (string, error) {
		<-release
		return "", errors.New("released")
	}
	c := start(path)
	t.Cleanup(func() {
		close(release)
		<-c.done
	})

	began := time.Now()
	Notify("v1.0.0")
	if elapsed := time.Since(began); elapsed > 10*time.Millisecond {
		t.Errorf("Notify took %s, want < 10ms", elapsed)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("cache reads = %d, want 1", got)
	}
	if got := notice(t); !strings.Contains(got, "v2.0.0") {
		t.Errorf("notice = %q, want stale cached v2.0.0", got)
	}
}

func TestFinishedFetchSurfacesAndIsCached(t *testing.T) {
	path := setup(t)
	reads := countReads(t)
	fetchLatestFn = func(context.Context) (string, error) { return "v3.1.4", nil }

	c := start(path)
	<-c.done
	Notify("v1.0.0")

	if got := notice(t); !strings.Contains(got, "v3.1.4") {
		t.Errorf("notice = %q, want fetched v3.1.4", got)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("cache reads = %d, want 1", got)
	}
	cached, err := readCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if cached.LatestVersion != "v3.1.4" || time.Since(cached.CheckedAt) > time.Minute {
		t.Errorf("cache = %+v, want fresh v3.1.4", cached)
	}
}

func TestNotifyWithoutStart(t *testing.T) {
	setup(t)
	Notify("v1.0.0")
	if got := notice(t); got != "" {
		t.Errorf("notice = %q, want none", got)
	}
}

func TestEnabled(t *testing.T) {
	setup(t)
	if !enabled() {
		t.Fatal("enabled() = false with defaults, want true")
	}

	options.Quiet = true
	if enabled() {
		t.Error("enabled() = true with --quiet, want false")
	}
	options.Quiet = false

	t.Setenv("SYNTHIENT_NO_UPDATE_CHECK", "1")
	if enabled() {
		t.Error("enabled() = true with SYNTHIENT_NO_UPDATE_CHECK, want false")
	}
	t.Setenv("SYNTHIENT_NO_UPDATE_CHECK", "")

	stderrIsTerminal = func() bool { return false }
	if enabled() {
		t.Error("enabled() = true with non-terminal stderr, want false")
	}
}

func TestStartIfEnabledQuietDoesNothing(t *testing.T) {
	setup(t)
	options.Quiet = true
	StartIfEnabled(&cobra.Command{Use: "status"})
	if active() != nil {
		t.Error("check started under --quiet")
	}
}

func TestSkipped(t *testing.T) {
	root := &cobra.Command{Use: "synthient", Version: "v1.0.0"}
	root.InitDefaultVersionFlag()
	status := &cobra.Command{Use: "status"}
	mcp := &cobra.Command{Use: "mcp"}
	stream := &cobra.Command{Use: "stream <stream>"}
	feeds := &cobra.Command{Use: "feeds"}
	feedsList := &cobra.Command{Use: "streams"}
	feeds.AddCommand(feedsList)
	root.AddCommand(status, mcp, stream, feeds)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()

	help, _, err := root.Find([]string{"help"})
	if err != nil {
		t.Fatal(err)
	}
	completion, _, err := root.Find([]string{"completion", "bash"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		cmd  *cobra.Command
		want bool
	}{
		{status, false},
		{feedsList, false},
		{root, false},
		{mcp, true},
		{stream, true},
		{help, true},
		{completion, true},
	}
	for _, c := range cases {
		if got := skipped(c.cmd); got != c.want {
			t.Errorf("skipped(%q) = %v, want %v", c.cmd.CommandPath(), got, c.want)
		}
	}

	err = root.ParseFlags([]string{"--version"})
	if err != nil {
		t.Fatal(err)
	}
	if !skipped(root) {
		t.Error("skipped(--version) = false, want true")
	}
}

func TestWriteCacheConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", cacheFileName)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = writeCache(path, cache{CheckedAt: time.Now(), LatestVersion: fmt.Sprintf("v1.%d.0", i)})
		}()
	}
	wg.Wait()

	c, err := readCache(path)
	if err != nil {
		t.Fatalf("cache unreadable after concurrent writes: %v", err)
	}
	if !strings.HasPrefix(c.LatestVersion, "v1.") {
		t.Errorf("cache = %+v", c)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("dir has %d entries, want only the cache (temp files leaked)", len(entries))
	}
}
