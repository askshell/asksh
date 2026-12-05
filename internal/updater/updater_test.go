package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func buildTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	r := require.New(t)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		r.NoError(tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(data)),
		}))
		_, err := tw.Write(data)
		r.NoError(err)
	}
	r.NoError(tw.Close())
	r.NoError(gz.Close())
	return buf.Bytes()
}

func buildZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	r := require.New(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		r.NoError(err)
		_, err = w.Write(data)
		r.NoError(err)
	}
	r.NoError(zw.Close())
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestCheckerCachedAndRefresh(t *testing.T) {
	r := require.New(t)
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	cachePath := filepath.Join(t.TempDir(), "update.json")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		if req.URL.Path == "/releases/latest" {
			http.Redirect(w, req, "/releases/tag/v0.2.0", http.StatusFound)
			return
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()

	checker := &Checker{
		ReleasesURL: srv.URL + "/releases",
		CachePath:   cachePath,
		HTTPClient:  srv.Client(),
		Now:         func() time.Time { return now },
		TTL:         24 * time.Hour,
	}

	// Cold cache: nothing to show yet, refresh is due.
	info, needsRefresh := checker.CachedCheck("0.1.0")
	r.False(info.Available())
	r.True(needsRefresh)

	// Refresh populates cache and returns update info.
	got, err := checker.Refresh(context.Background(), "0.1.0")
	r.NoError(err)
	r.Equal(Info{Current: "0.1.0", Latest: "0.2.0"}, got)
	r.Equal(int32(1), hits.Load())

	// Warm cache: instant info, no refresh needed.
	info, needsRefresh = checker.CachedCheck("0.1.0")
	r.True(info.Available())
	r.Equal("0.2.0", info.Latest)
	r.False(needsRefresh)

	// Stale cache after 25 hours: still shows cached info, triggers refresh.
	now = now.Add(25 * time.Hour)
	info, needsRefresh = checker.CachedCheck("0.1.0")
	r.True(info.Available())
	r.True(needsRefresh)

	// Dev/prerelease build is skipped.
	info, needsRefresh = checker.CachedCheck("0.0.0-abc1234")
	r.False(info.Available())
	r.False(needsRefresh)

	// Opt-out via env var skips check.
	t.Setenv(EnvNoUpdateCheck, "1")
	info, needsRefresh = checker.CachedCheck("0.1.0")
	r.False(info.Available())
	r.False(needsRefresh)
}

func TestCheckerRefreshErrorSilent(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	checker := &Checker{
		ReleasesURL: srv.URL + "/releases",
		CachePath:   filepath.Join(t.TempDir(), "update.json"),
		HTTPClient:  srv.Client(),
	}
	info, err := checker.Refresh(context.Background(), "0.1.0")
	r.Error(err)
	r.False(info.Available())
}

func TestUpdateArchivesAndVerification(t *testing.T) {
	tests := map[string]struct {
		goos        string
		goarch      string
		archiveName string
		binName     string
		makeArchive func(t *testing.T, content []byte) []byte
	}{
		"tar.gz unix binary": {
			goos:        "linux",
			goarch:      "amd64",
			archiveName: "asksh_0.2.0_linux_amd64.tar.gz",
			binName:     "asksh",
			makeArchive: func(t *testing.T, content []byte) []byte {
				return buildTarGz(t, map[string][]byte{
					"README.md": []byte("readme"),
					"asksh":     content,
				})
			},
		},
		"zip windows binary": {
			goos:        "windows",
			goarch:      "amd64",
			archiveName: "asksh_0.2.0_windows_amd64.zip",
			binName:     "asksh.exe",
			makeArchive: func(t *testing.T, content []byte) []byte {
				return buildZip(t, map[string][]byte{
					"README.md": []byte("readme"),
					"asksh.exe": content,
				})
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			wantBytes := []byte("new-asksh-binary-v0.2.0")
			archiveBytes := tc.makeArchive(t, wantBytes)
			checksums := fmt.Sprintf("%s  %s\n", sha256Hex(archiveBytes), tc.archiveName)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/releases/latest":
					http.Redirect(w, req, "/releases/tag/v0.2.0", http.StatusFound)
				case "/releases/download/v0.2.0/checksums.txt":
					_, _ = w.Write([]byte(checksums))
				case "/releases/download/v0.2.0/" + tc.archiveName:
					_, _ = w.Write(archiveBytes)
				default:
					http.NotFound(w, req)
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			realExec := filepath.Join(dir, tc.binName)
			r.NoError(os.WriteFile(realExec, []byte("old-binary"), 0o755))
			wantExec, err := filepath.EvalSymlinks(realExec)
			r.NoError(err)

			execArg := realExec
			if runtime.GOOS != "windows" {
				linkExec := filepath.Join(dir, "asksh-link")
				r.NoError(os.Symlink(realExec, linkExec))
				execArg = linkExec
			}

			cachePath := filepath.Join(dir, "update.json")
			var progress bytes.Buffer
			res, err := Update(context.Background(), Options{
				CurrentVersion: "0.1.0",
				ReleasesURL:    srv.URL + "/releases",
				CachePath:      cachePath,
				ExecPath:       execArg,
				GOOS:           tc.goos,
				GOARCH:         tc.goarch,
				HTTPClient:     srv.Client(),
				Progress:       &progress,
			})
			r.NoError(err)
			r.False(res.AlreadyLatest)
			r.Equal("0.1.0", res.Previous)
			r.Equal("0.2.0", res.Updated)
			r.Equal(wantExec, res.ExecPath)
			r.Contains(progress.String(), "Updating asksh v0.1.0 → v0.2.0")

			gotBytes, err := os.ReadFile(realExec)
			r.NoError(err)
			r.Equal(wantBytes, gotBytes)

			if runtime.GOOS != "windows" {
				info, err := os.Stat(realExec)
				r.NoError(err)
				r.Equal(os.FileMode(0o755), info.Mode().Perm())
			}

			cached, ok := LoadCache(cachePath)
			r.True(ok)
			r.Equal("0.2.0", cached.Latest)
		})
	}
}

func TestUpdateAlreadyLatestSkipsArchiveDownload(t *testing.T) {
	r := require.New(t)
	var downloadHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/releases/latest":
			http.Redirect(w, req, "/releases/tag/v0.2.0", http.StatusFound)
		default:
			downloadHits.Add(1)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()

	res, err := Update(context.Background(), Options{
		CurrentVersion: "0.2.0",
		ReleasesURL:    srv.URL + "/releases",
		CachePath:      filepath.Join(t.TempDir(), "update.json"),
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	})
	r.NoError(err)
	r.True(res.AlreadyLatest)
	r.Equal("0.2.0", res.Updated)
	r.Zero(downloadHits.Load())
}

func TestUpdateFailureLeavesOriginalBinaryIntact(t *testing.T) {
	tests := map[string]struct {
		handler func(archiveBytes []byte) http.HandlerFunc
	}{
		"checksum mismatch": {
			handler: func(archiveBytes []byte) http.HandlerFunc {
				return func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case "/releases/latest":
						http.Redirect(w, req, "/releases/tag/v0.2.0", http.StatusFound)
					case "/releases/download/v0.2.0/checksums.txt":
						_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  asksh_0.2.0_linux_amd64.tar.gz\n"))
					case "/releases/download/v0.2.0/asksh_0.2.0_linux_amd64.tar.gz":
						_, _ = w.Write(archiveBytes)
					default:
						http.NotFound(w, req)
					}
				}
			},
		},
		"missing checksum entry": {
			handler: func(archiveBytes []byte) http.HandlerFunc {
				return func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case "/releases/latest":
						http.Redirect(w, req, "/releases/tag/v0.2.0", http.StatusFound)
					case "/releases/download/v0.2.0/checksums.txt":
						_, _ = w.Write([]byte("abcd  other_file.tar.gz\n"))
					default:
						http.NotFound(w, req)
					}
				}
			},
		},
		"missing redirect": {
			handler: func(_ []byte) http.HandlerFunc {
				return func(w http.ResponseWriter, req *http.Request) {
					http.NotFound(w, req)
				}
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			archiveBytes := buildTarGz(t, map[string][]byte{"asksh": []byte("new-binary")})
			srv := httptest.NewServer(tc.handler(archiveBytes))
			defer srv.Close()

			execPath := filepath.Join(t.TempDir(), "asksh")
			orig := []byte("original-asksh-binary")
			r.NoError(os.WriteFile(execPath, orig, 0o755))

			_, err := Update(context.Background(), Options{
				CurrentVersion: "0.1.0",
				ReleasesURL:    srv.URL + "/releases",
				ExecPath:       execPath,
				GOOS:           "linux",
				GOARCH:         "amd64",
				HTTPClient:     srv.Client(),
			})
			r.Error(err)

			got, readErr := os.ReadFile(execPath)
			r.NoError(readErr)
			r.Equal(orig, got)
		})
	}
}
