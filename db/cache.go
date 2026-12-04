package db

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// versionsFile is the per-file version manifest kept in the cache directory.
// It maps each cached CDN filename to the MTGJSON version it was downloaded at.
const versionsFile = "versions.json"

// CacheManager downloads and caches MTGJSON data files from the CDN.
// It checks Meta.json for version changes and re-downloads each file whose
// recorded version no longer matches the CDN.
type CacheManager struct {
	CacheDir   string
	Offline    bool
	Timeout    int64 // seconds
	onProgress ProgressFunc

	baseURL string // CDN base URL; overridable in tests

	client     *http.Client
	clientOnce sync.Once

	verMu     sync.Mutex // guards remoteVer
	remoteVer string

	mu       sync.Mutex // guards inFlight and the versions manifest
	inFlight map[string]*download
}

// download is an in-flight fetch that concurrent callers can wait on.
type download struct {
	done chan struct{}
	err  error
}

// NewCacheManager creates a CacheManager from the given Config.
func NewCacheManager(cfg *Config) (*CacheManager, error) {
	cm := &CacheManager{
		CacheDir:   cfg.CacheDir,
		Offline:    cfg.Offline,
		Timeout:    int64(cfg.Timeout.Seconds()),
		onProgress: cfg.OnProgress,
		baseURL:    CDNBase,
		inFlight:   make(map[string]*download),
	}
	if err := os.MkdirAll(cm.CacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("mtgjson: create cache dir: %w", err)
	}
	return cm, nil
}

func (m *CacheManager) httpClient() *http.Client {
	m.clientOnce.Do(func() {
		m.client = &http.Client{
			Timeout: 0, // we handle timeouts per-request via context
		}
	})
	return m.client
}

// Close releases the HTTP client resources.
func (m *CacheManager) Close() {
	if m.client != nil {
		m.client.CloseIdleConnections()
	}
}

// loadVersions reads the per-file version manifest. A missing or unreadable
// manifest yields an empty map, so every file is treated as unversioned.
// Callers must hold m.mu.
func (m *CacheManager) loadVersions() map[string]string {
	versions := map[string]string{}
	data, err := os.ReadFile(filepath.Join(m.CacheDir, versionsFile))
	if err != nil {
		return versions
	}
	if err := json.Unmarshal(data, &versions); err != nil || versions == nil {
		return map[string]string{}
	}
	return versions
}

// saveFileVersion records the version a file was downloaded at. The manifest
// is re-read first so entries written by other processes are preserved, and
// replaced atomically.
func (m *CacheManager) saveFileVersion(filename, version string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	versions := m.loadVersions()
	versions[filename] = version
	data, err := json.MarshalIndent(versions, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(m.CacheDir, versionsFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		slog.Warn("Failed to write cache version manifest", "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		slog.Warn("Failed to write cache version manifest", "error", err)
	}
}

// fileVersion returns the version recorded for a cached file, or "" if none.
func (m *CacheManager) fileVersion(filename string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loadVersions()[filename]
}

// RemoteVersion fetches the current MTGJSON version from Meta.json on the CDN.
// The result is cached until ResetRemoteVersion is called.
// Returns empty string if offline or unreachable.
func (m *CacheManager) RemoteVersion(ctx context.Context) string {
	m.verMu.Lock()
	defer m.verMu.Unlock()

	if m.remoteVer != "" {
		return m.remoteVer
	}
	if m.Offline {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/Meta.json", nil)
	if err != nil {
		return ""
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		slog.Warn("Failed to fetch MTGJSON version from CDN", "error", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("MTGJSON CDN returned non-200", "status", resp.StatusCode)
		return ""
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ""
	}
	// Try data.version, then meta.version
	for _, key := range []string{"data", "meta"} {
		if d, ok := data[key].(map[string]any); ok {
			if v, ok := d["version"].(string); ok && v != "" {
				m.remoteVer = v
				return v
			}
		}
	}
	return ""
}

// IsStale reports whether any cached data file is out of date compared to the
// CDN. Files that are not cached are ignored (they are downloaded on demand),
// so an empty cache is never stale. Returns false if the CDN version cannot
// be determined.
func (m *CacheManager) IsStale(ctx context.Context) bool {
	remote := m.RemoteVersion(ctx)
	if remote == "" {
		return false // can't check, assume fresh
	}
	m.mu.Lock()
	versions := m.loadVersions()
	m.mu.Unlock()

	for _, files := range []map[string]string{ParquetFiles, JSONFiles} {
		for _, filename := range files {
			if versions[filename] != remote && fileExists(filepath.Join(m.CacheDir, filename)) {
				return true
			}
		}
	}
	return false
}

func (m *CacheManager) downloadFile(ctx context.Context, filename string, dest string) error {
	url := m.baseURL + "/" + filename
	slog.Info("Downloading", "url", url)

	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}

	tmpDest := dest + ".tmp"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", filename, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", filename, resp.StatusCode)
	}

	total := resp.ContentLength
	f, err := os.Create(tmpDest)
	if err != nil {
		return err
	}

	var downloaded int64
	buf := make([]byte, 65536)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				f.Close()
				os.Remove(tmpDest)
				return wErr
			}
			downloaded += int64(n)
			if m.onProgress != nil {
				m.onProgress(filename, downloaded, total)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			f.Close()
			os.Remove(tmpDest)
			return fmt.Errorf("download %s: %w", filename, readErr)
		}
	}
	f.Close()

	if err := os.Rename(tmpDest, dest); err != nil {
		os.Remove(tmpDest)
		return err
	}
	return nil
}

// fetchFile handles deduplicated downloading: if another goroutine is already
// downloading the same file, block until it finishes (and share its result)
// instead of starting a second download. On success the file is recorded in
// the manifest at the given version.
func (m *CacheManager) fetchFile(ctx context.Context, filename, localPath, version string) error {
	m.mu.Lock()
	if d, ok := m.inFlight[filename]; ok {
		// Another goroutine is downloading — wait for it
		m.mu.Unlock()
		select {
		case <-d.done:
			return d.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d := &download{done: make(chan struct{})}
	m.inFlight[filename] = d
	m.mu.Unlock()

	d.err = m.downloadFile(ctx, filename, localPath)
	if d.err == nil && version != "" {
		m.saveFileVersion(filename, version)
	}

	m.mu.Lock()
	delete(m.inFlight, filename)
	m.mu.Unlock()
	close(d.done)
	return d.err
}

// ensure returns the local path of a CDN file, downloading it when it is
// missing or when its recorded version differs from the CDN's. Staleness is
// tracked per file, so refreshing one file never marks the others as current.
func (m *CacheManager) ensure(ctx context.Context, kind, filename string) (string, error) {
	localPath := filepath.Join(m.CacheDir, filename)
	exists := fileExists(localPath)

	if m.Offline {
		if exists {
			return localPath, nil
		}
		return "", fmt.Errorf("mtgjson: %s file %s not cached and offline mode is enabled", kind, filename)
	}

	// The version is captured before downloading: if the CDN publishes a new
	// build mid-download the file is recorded at the older version and simply
	// re-fetched on the next check, never mislabelled as newer than it is.
	remote := m.RemoteVersion(ctx)
	stale := remote != "" && m.fileVersion(filename) != remote

	if !exists || stale {
		if err := m.fetchFile(ctx, filename, localPath, remote); err != nil {
			return "", err
		}
	}
	return localPath, nil
}

// EnsureParquet ensures a parquet file is cached locally, downloading if needed.
func (m *CacheManager) EnsureParquet(ctx context.Context, viewName string) (string, error) {
	filename, ok := ParquetFiles[viewName]
	if !ok {
		return "", fmt.Errorf("mtgjson: unknown parquet view %q", viewName)
	}
	return m.ensure(ctx, "parquet", filename)
}

// EnsureJSON ensures a JSON file is cached locally, downloading if needed.
func (m *CacheManager) EnsureJSON(ctx context.Context, name string) (string, error) {
	filename, ok := JSONFiles[name]
	if !ok {
		return "", fmt.Errorf("mtgjson: unknown JSON file %q", name)
	}
	return m.ensure(ctx, "JSON", filename)
}

// LoadJSON loads and parses a JSON file (handles .gz transparently).
func (m *CacheManager) LoadJSON(ctx context.Context, name string) (map[string]any, error) {
	path, err := m.EnsureJSON(ctx, name)
	if err != nil {
		return nil, err
	}
	return readJSONFile(path)
}

// Clear removes all cached files and recreates the cache directory.
func (m *CacheManager) Clear() error {
	if err := os.RemoveAll(m.CacheDir); err != nil {
		return err
	}
	return os.MkdirAll(m.CacheDir, 0o755)
}

// ResetRemoteVersion clears the cached remote version so it's re-fetched.
func (m *CacheManager) ResetRemoteVersion() {
	m.verMu.Lock()
	m.remoteVer = ""
	m.verMu.Unlock()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readJSONFile(path string) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var reader io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gr, err := gzip.NewReader(f)
		if err != nil {
			// Corrupt gz file — remove it
			f.Close()
			os.Remove(path)
			return nil, fmt.Errorf("mtgjson: corrupt cache file %s: %w", filepath.Base(path), err)
		}
		defer gr.Close()
		reader = gr
	}

	var result map[string]any
	if err := json.NewDecoder(reader).Decode(&result); err != nil {
		// Corrupt JSON — remove cached file
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("mtgjson: corrupt cache file %s: %w", filepath.Base(path), err)
	}
	return result, nil
}
