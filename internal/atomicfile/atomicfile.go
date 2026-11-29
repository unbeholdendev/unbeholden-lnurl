// Package atomicfile replaces files so that a crash leaves either the old
// content or the new, never a mix.
package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Write replaces path with data, readable only by its owner, creating the
// directory if needed. The data is synced to disk before the rename. An error
// means path still holds its old content.
func Write(path string, data []byte) error {
	return write(path, data, false)
}

// ErrUncertain means the file was replaced but the rename could not be synced.
var ErrUncertain = errors.New("file replacement durability uncertain")

// WriteDurable replaces path and syncs the rename and directory ancestry.
func WriteDurable(path string, data []byte) error {
	return write(path, data, true)
}

func write(path string, data []byte, durable bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if durable {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return err
		}
		for resolved != filepath.Dir(resolved) {
			resolved = filepath.Dir(resolved)
			if err := syncDir(resolved); err != nil {
				return err
			}
		}
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	err = syncDir(dir)
	if durable && err != nil {
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
