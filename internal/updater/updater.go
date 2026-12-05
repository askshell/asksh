package updater

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultReleasesURL is the base URL for asksh GitHub releases.
	DefaultReleasesURL = "https://github.com/askshell/asksh/releases"

	// DefaultCheckTimeout bounds background update checks.
	DefaultCheckTimeout = 3 * time.Second

	maxChecksumsBytes = 1 << 20
	maxArchiveBytes   = 200 << 20
)

// Info describes an available asksh release update.
type Info struct {
	Current string
	Latest  string
}

// Available reports whether Latest is strictly newer than Current.
func (i Info) Available() bool {
	return IsNewer(i.Latest, i.Current)
}

// Checker performs cached and background update checks against GitHub releases.
type Checker struct {
	ReleasesURL string
	CachePath   string
	HTTPClient  *http.Client
	Now         func() time.Time
	TTL         time.Duration
}

// NewChecker creates a Checker configured with default release URL, TTL, and clock.
func NewChecker(cachePath string) *Checker {
	return &Checker{
		ReleasesURL: DefaultReleasesURL,
		CachePath:   cachePath,
		TTL:         DefaultCheckTTL,
		Now:         time.Now,
	}
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checker) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultCheckTTL
}

func (c *Checker) releasesURL() string {
	if strings.TrimSpace(c.ReleasesURL) != "" {
		return c.ReleasesURL
	}
	return DefaultReleasesURL
}

func (c *Checker) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: DefaultCheckTimeout}
}

// CachedCheck returns any cached update info and reports whether a background refresh is due.
func (c *Checker) CachedCheck(current string) (Info, bool) {
	if CheckDisabled() || !IsReleaseVersion(current) {
		return Info{}, false
	}

	now := c.now()
	cache, ok := LoadCache(c.CachePath)
	var info Info
	if ok && IsNewer(cache.Latest, current) {
		info = Info{
			Current: NormalizeVersion(current),
			Latest:  NormalizeVersion(cache.Latest),
		}
	}

	needsRefresh := !ok || now.Sub(cache.CheckedAt) >= c.ttl() || cache.CheckedAt.After(now)
	return info, needsRefresh
}

// Refresh queries the latest release version, updates the cache, and returns Info if newer.
func (c *Checker) Refresh(ctx context.Context, current string) (Info, error) {
	if CheckDisabled() || !IsReleaseVersion(current) {
		return Info{}, nil
	}

	latest, err := ResolveLatest(ctx, c.httpClient(), c.releasesURL(), current)
	if err != nil {
		return Info{}, err
	}

	if c.CachePath != "" {
		_ = SaveCache(c.CachePath, CheckCache{
			Latest:    latest,
			CheckedAt: c.now(),
		})
	}

	if IsNewer(latest, current) {
		return Info{
			Current: NormalizeVersion(current),
			Latest:  latest,
		}, nil
	}
	return Info{}, nil
}

// ResolveLatest resolves the latest release semver via the /releases/latest redirect without hitting the GitHub API.
func ResolveLatest(ctx context.Context, baseClient *http.Client, releasesURL, currentVersion string) (string, error) {
	var client http.Client
	if baseClient != nil {
		client = *baseClient
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if strings.Contains(req.URL.Path, "/releases/tag/") {
			return http.ErrUseLastResponse
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	}

	target := strings.TrimRight(releasesURL, "/") + "/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", fmt.Errorf("building release check request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent(currentVersion))

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("checking latest release: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("unexpected status %d from %s", resp.StatusCode, target)
	}

	locURL, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("reading redirect location: %w", err)
	}
	_, rawTag, ok := strings.Cut(locURL.Path, "/releases/tag/")
	if !ok {
		return "", fmt.Errorf("unexpected release redirect path %q", locURL.Path)
	}
	tag := strings.Trim(rawTag, "/")
	if tag == "" || strings.Contains(tag, "/") {
		return "", fmt.Errorf("invalid release tag in redirect %q", locURL.Path)
	}
	if _, err := ParseVersion(tag); err != nil {
		return "", err
	}
	return NormalizeVersion(tag), nil
}

func userAgent(currentVersion string) string {
	v := NormalizeVersion(currentVersion)
	if v == "" {
		v = "dev"
	}
	return "asksh/" + v
}

// Options configures a self-update run.
type Options struct {
	CurrentVersion string
	ReleasesURL    string
	CachePath      string
	ExecPath       string
	GOOS           string
	GOARCH         string
	HTTPClient     *http.Client
	Progress       io.Writer
}

// Result describes the outcome of Update.
type Result struct {
	Previous      string
	Updated       string
	ExecPath      string
	AlreadyLatest bool
}

// Update downloads, checksum-verifies, and atomically installs the latest release binary.
func Update(ctx context.Context, opts Options) (Result, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = detectArch(goos, runtime.GOARCH)
	}
	archiveExt, binName, err := platformAssetSpec(goos, goarch)
	if err != nil {
		return Result{}, err
	}

	releasesURL := opts.ReleasesURL
	if strings.TrimSpace(releasesURL) == "" {
		releasesURL = DefaultReleasesURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}

	latest, err := ResolveLatest(ctx, client, releasesURL, opts.CurrentVersion)
	if err != nil {
		return Result{}, err
	}

	prev := NormalizeVersion(opts.CurrentVersion)
	if IsReleaseVersion(opts.CurrentVersion) && !IsNewer(latest, opts.CurrentVersion) {
		if opts.CachePath != "" {
			_ = SaveCache(opts.CachePath, CheckCache{Latest: latest, CheckedAt: time.Now()})
		}
		return Result{
			Previous:      prev,
			Updated:       latest,
			AlreadyLatest: true,
		}, nil
	}

	execPath := opts.ExecPath
	if execPath == "" {
		execPath, err = os.Executable()
		if err != nil {
			return Result{}, fmt.Errorf("locating current executable: %w", err)
		}
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		return Result{}, fmt.Errorf("resolving executable path %s: %w", execPath, err)
	}

	if opts.Progress != nil {
		if IsReleaseVersion(opts.CurrentVersion) {
			_, _ = fmt.Fprintf(opts.Progress, "Updating asksh v%s → v%s (%s/%s)...\n", prev, latest, goos, goarch)
		} else {
			_, _ = fmt.Fprintf(opts.Progress, "Installing asksh v%s (%s/%s)...\n", latest, goos, goarch)
		}
	}

	tmpDir, err := os.MkdirTemp("", "asksh-update-*")
	if err != nil {
		return Result{}, fmt.Errorf("creating temp directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	archiveName := fmt.Sprintf("asksh_%s_%s_%s.%s", latest, goos, goarch, archiveExt)
	baseDownload := strings.TrimRight(releasesURL, "/") + "/download/v" + latest

	checksumsData, err := downloadBytes(ctx, client, baseDownload+"/checksums.txt", opts.CurrentVersion, maxChecksumsBytes)
	if err != nil {
		return Result{}, fmt.Errorf("downloading checksums.txt: %w", err)
	}
	wantSum, err := findChecksum(checksumsData, archiveName)
	if err != nil {
		return Result{}, err
	}

	archivePath := filepath.Join(tmpDir, archiveName)
	gotSum, err := downloadFileAndHash(ctx, client, baseDownload+"/"+archiveName, archivePath, opts.CurrentVersion, maxArchiveBytes)
	if err != nil {
		return Result{}, fmt.Errorf("downloading %s: %w", archiveName, err)
	}
	if !strings.EqualFold(gotSum, wantSum) {
		return Result{}, fmt.Errorf("checksum mismatch for %s: want %s, got %s", archiveName, wantSum, gotSum)
	}

	extractedPath := filepath.Join(tmpDir, binName)
	if archiveExt == "zip" {
		err = extractFromZip(archivePath, binName, extractedPath)
	} else {
		err = extractFromTarGz(archivePath, binName, extractedPath)
	}
	if err != nil {
		return Result{}, fmt.Errorf("extracting %s from %s: %w", binName, archiveName, err)
	}

	if err := replaceBinary(extractedPath, execPath); err != nil {
		return Result{}, err
	}

	if opts.CachePath != "" {
		_ = SaveCache(opts.CachePath, CheckCache{Latest: latest, CheckedAt: time.Now()})
	}

	return Result{
		Previous: prev,
		Updated:  latest,
		ExecPath: execPath,
	}, nil
}

func platformAssetSpec(goos, goarch string) (archiveExt, binName string, err error) {
	switch goos {
	case "darwin", "linux":
		archiveExt = "tar.gz"
		binName = "asksh"
	case "windows":
		archiveExt = "zip"
		binName = "asksh.exe"
	default:
		return "", "", fmt.Errorf("unsupported operating system: %s", goos)
	}

	switch goarch {
	case "amd64", "arm64":
		return archiveExt, binName, nil
	default:
		return "", "", fmt.Errorf("unsupported architecture: %s", goarch)
	}
}

func downloadBytes(ctx context.Context, client *http.Client, url, currentVersion string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent(currentVersion))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeded %d bytes", limit)
	}
	return data, nil
}

func downloadFileAndHash(ctx context.Context, client *http.Client, url, dstPath, currentVersion string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent(currentVersion))

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", fmt.Errorf("download exceeded %d bytes", limit)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func findChecksum(checksumsData []byte, archiveName string) (string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(checksumsData))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == archiveName {
			return strings.ToLower(fields[0]), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("checksum entry for %s not found in checksums.txt", archiveName)
}

func extractFromTarGz(archivePath, binName, dstPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() {
		_ = gz.Close()
	}()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		if path.Base(clean) != binName {
			continue
		}
		return writeLimitedFile(dstPath, tr, maxArchiveBytes)
	}
	return fmt.Errorf("binary %s not found in archive", binName)
}

func extractFromZip(archivePath, binName, dstPath string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer func() {
		_ = zr.Close()
	}()

	for _, f := range zr.File {
		if !f.Mode().IsRegular() {
			continue
		}
		clean := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if path.Base(clean) != binName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeLimitedFile(dstPath, rc, maxArchiveBytes)
		_ = rc.Close()
		return err
	}
	return fmt.Errorf("binary %s not found in archive", binName)
}

func writeLimitedFile(dstPath string, r io.Reader, limit int64) error {
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(r, limit+1))
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n > limit {
		return fmt.Errorf("extracted binary exceeded %d bytes", limit)
	}
	return nil
}
