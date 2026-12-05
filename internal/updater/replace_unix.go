//go:build !windows

package updater

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func replaceBinary(srcPath, dstPath string) error {
	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".asksh-update-*")
	if err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("cannot write to %s: permission denied (check directory permissions or run with sudo)", dstPath)
		}
		return fmt.Errorf("creating temp binary in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	src, err := os.Open(srcPath)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	_, copyErr := io.Copy(tmp, src)
	_ = src.Close()
	if copyErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("staging updated binary: %w", copyErr)
	}

	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting executable permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing staged binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing staged binary: %w", err)
	}

	if err := os.Rename(tmpPath, dstPath); err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("cannot write to %s: permission denied (check directory permissions or run with sudo)", dstPath)
		}
		return fmt.Errorf("replacing %s: %w", dstPath, err)
	}
	cleanup = false
	return nil
}
