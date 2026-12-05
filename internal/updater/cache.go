package updater

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultCheckTTL is how long a cached update check remains fresh.
	DefaultCheckTTL = 24 * time.Hour

	// EnvNoUpdateCheck disables background update checks when set to a truthy value.
	EnvNoUpdateCheck = "ASKSH_NO_UPDATE_CHECK"
)

// CheckCache stores the last resolved release version and check timestamp.
type CheckCache struct {
	Latest    string    `json:"latest"`
	CheckedAt time.Time `json:"checked_at"`
}

// CheckDisabled reports whether background update checks are disabled via ASKSH_NO_UPDATE_CHECK.
func CheckDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(EnvNoUpdateCheck)))
	switch v {
	case "", "0", "false", "no":
		return false
	default:
		return true
	}
}

// LoadCache reads a CheckCache from path, returning false if missing or invalid.
func LoadCache(path string) (CheckCache, bool) {
	if path == "" {
		return CheckCache{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return CheckCache{}, false
	}
	var c CheckCache
	if err := json.Unmarshal(data, &c); err != nil {
		return CheckCache{}, false
	}
	if c.Latest == "" || c.CheckedAt.IsZero() {
		return CheckCache{}, false
	}
	return c, true
}

// SaveCache atomically writes c to path, creating parent directories if needed.
func SaveCache(path string, c CheckCache) error {
	if path == "" {
		return errors.New("empty cache path")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".update-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
