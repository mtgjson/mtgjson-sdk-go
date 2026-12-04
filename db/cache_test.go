package db

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeCDN serves Meta.json and data files, stamping every file body with the
// version that was current when it was served.
type fakeCDN struct {
	*httptest.Server
	version atomic.Value // string

	mu   sync.Mutex
	hits map[string]int // request path -> count
	fail map[string]bool
}

func newFakeCDN(t *testing.T, version string) *fakeCDN {
	t.Helper()
	cdn := &fakeCDN{hits: map[string]int{}, fail: map[string]bool{}}
	cdn.version.Store(version)
	cdn.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[1:]
		cdn.mu.Lock()
		cdn.hits[path]++
		fail := cdn.fail[path]
		cdn.mu.Unlock()

		v := cdn.version.Load().(string)
		switch {
		case fail:
			http.Error(w, "boom", http.StatusInternalServerError)
		case path == "Meta.json":
			fmt.Fprintf(w, `{"data":{"version":%q,"date":"2026-01-01"}}`, v)
		default:
			fmt.Fprintf(w, "%s@%s", path, v)
		}
	}))
	t.Cleanup(cdn.Close)
	return cdn
}

func (c *fakeCDN) hitCount(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[path]
}

func newTestCache(t *testing.T, cdn *fakeCDN, dir string) *CacheManager {
	t.Helper()
	cfg := DefaultConfig()
	cfg.CacheDir = dir
	cm, err := NewCacheManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cm.baseURL = cdn.URL
	t.Cleanup(cm.Close)
	return cm
}

func ensureParquets(t *testing.T, cm *CacheManager, views ...string) {
	t.Helper()
	for _, view := range views {
		if _, err := cm.EnsureParquet(context.Background(), view); err != nil {
			t.Fatalf("EnsureParquet(%s): %v", view, err)
		}
	}
}

func assertFileVersion(t *testing.T, cm *CacheManager, view, version string) {
	t.Helper()
	filename := ParquetFiles[view]
	data, err := os.ReadFile(filepath.Join(cm.CacheDir, filename))
	if err != nil {
		t.Fatal(err)
	}
	if want := filename + "@" + version; string(data) != want {
		t.Errorf("%s: cached content = %q, want %q", view, data, want)
	}
}

var testViews = []string{"cards", "card_identifiers", "sets"}

// A fresh process on a stale cache must re-download every requested file,
// not just the first one (issue #8).
func TestCacheStaleRedownloadsEveryFile(t *testing.T) {
	cdn := newFakeCDN(t, "5.2.0+20260101")
	dir := t.TempDir()

	ensureParquets(t, newTestCache(t, cdn, dir), testViews...)

	cdn.version.Store("5.2.0+20260102")
	cm := newTestCache(t, cdn, dir) // new process: no cached remote version
	if !cm.IsStale(context.Background()) {
		t.Fatal("IsStale = false, want true")
	}
	ensureParquets(t, cm, testViews...)

	for _, view := range testViews {
		assertFileVersion(t, cm, view, "5.2.0+20260102")
		if n := cdn.hitCount(ParquetFiles[view]); n != 2 {
			t.Errorf("%s: downloaded %d times, want 2", view, n)
		}
	}
	if cm.IsStale(context.Background()) {
		t.Error("IsStale = true after refreshing every cached file")
	}
}

// Within one process the remote version is cached until reset; after a reset
// every file is re-checked individually, and current files are not re-fetched.
func TestCacheResetRemoteVersionRechecksPerFile(t *testing.T) {
	cdn := newFakeCDN(t, "v1")
	cm := newTestCache(t, cdn, t.TempDir())
	ctx := context.Background()

	ensureParquets(t, cm, testViews...)
	cdn.version.Store("v2")

	if cm.IsStale(ctx) {
		t.Fatal("IsStale = true before the remote version was reset")
	}
	cm.ResetRemoteVersion()
	if !cm.IsStale(ctx) {
		t.Fatal("IsStale = false after reset, want true")
	}

	// Refreshing one file must leave the others stale.
	ensureParquets(t, cm, "cards")
	if !cm.IsStale(ctx) {
		t.Fatal("IsStale = false after refreshing only one of three files")
	}
	assertFileVersion(t, cm, "cards", "v2")
	assertFileVersion(t, cm, "sets", "v1")

	ensureParquets(t, cm, testViews...)
	ensureParquets(t, cm, testViews...) // already current: no extra downloads
	for _, view := range testViews {
		assertFileVersion(t, cm, view, "v2")
		if n := cdn.hitCount(ParquetFiles[view]); n != 2 {
			t.Errorf("%s: downloaded %d times, want 2", view, n)
		}
	}
	if cm.IsStale(ctx) {
		t.Error("IsStale = true after refreshing every cached file")
	}
}

// A cache written by an older SDK has only the shared version.txt, which
// cannot say which files are actually current, so each file is re-fetched once.
func TestCacheLegacyVersionFileIsNotTrusted(t *testing.T) {
	cdn := newFakeCDN(t, "v2")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "parquet"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, view := range testViews {
		name := ParquetFiles[view]
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"@v1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "version.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	cm := newTestCache(t, cdn, dir)
	ensureParquets(t, cm, testViews...)
	for _, view := range testViews {
		assertFileVersion(t, cm, view, "v2")
	}
}

func TestCacheEmptyIsNotStale(t *testing.T) {
	cm := newTestCache(t, newFakeCDN(t, "v1"), t.TempDir())
	if cm.IsStale(context.Background()) {
		t.Error("IsStale = true for an empty cache")
	}
}

// A failed refresh must not mark the file as current.
func TestCacheFailedDownloadStaysStale(t *testing.T) {
	cdn := newFakeCDN(t, "v1")
	cm := newTestCache(t, cdn, t.TempDir())
	ctx := context.Background()
	ensureParquets(t, cm, "cards")

	cdn.version.Store("v2")
	cm.ResetRemoteVersion()
	cdn.mu.Lock()
	cdn.fail[ParquetFiles["cards"]] = true
	cdn.mu.Unlock()

	if _, err := cm.EnsureParquet(ctx, "cards"); err == nil {
		t.Fatal("EnsureParquet succeeded, want download error")
	}
	if !cm.IsStale(ctx) {
		t.Error("IsStale = false after a failed refresh")
	}
	assertFileVersion(t, cm, "cards", "v1") // old copy left intact
}

func TestCacheOfflineUsesCachedFiles(t *testing.T) {
	cdn := newFakeCDN(t, "v1")
	dir := t.TempDir()
	ensureParquets(t, newTestCache(t, cdn, dir), "cards")
	cdn.version.Store("v2")

	cm := newTestCache(t, cdn, dir)
	cm.Offline = true
	ensureParquets(t, cm, "cards")
	assertFileVersion(t, cm, "cards", "v1")
	if _, err := cm.EnsureParquet(context.Background(), "sets"); err == nil {
		t.Error("EnsureParquet(sets) succeeded offline with no cached file")
	}
	if n := cdn.hitCount("Meta.json"); n != 1 {
		t.Errorf("Meta.json fetched %d times, want 1 (none while offline)", n)
	}
}

func TestCacheConcurrentEnsureDownloadsOnce(t *testing.T) {
	cdn := newFakeCDN(t, "v1")
	cm := newTestCache(t, cdn, t.TempDir())

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		for _, view := range testViews {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := cm.EnsureParquet(context.Background(), view); err != nil {
					t.Errorf("EnsureParquet(%s): %v", view, err)
				}
			}()
		}
	}
	wg.Wait()
	for _, view := range testViews {
		assertFileVersion(t, cm, view, "v1")
	}
	if cm.IsStale(context.Background()) {
		t.Error("IsStale = true after concurrent downloads")
	}
}
