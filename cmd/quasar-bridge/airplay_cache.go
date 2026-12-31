package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// station-airplay extracts a PCM executable under pcm/<sha256>/station-pcm.
// The directory can also contain pairing keys and user files. Only delete
// a regular file whose content matches its cache key, never the state tree.
func cleanAirPlayCache(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	root, err := os.OpenRoot(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat("pcm")
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(root.FS(), "pcm")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != sha256.Size*2 {
			continue
		}
		dir := filepath.Join("pcm", entry.Name())
		path := filepath.Join(dir, "station-pcm")
		info, err := root.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		f, err := root.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, io.LimitReader(f, info.Size()+1))
		f.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != entry.Name() {
			continue
		}
		if err := root.Remove(path); err != nil {
			return err
		}
		_ = root.Remove(dir) // succeeds only if empty
	}
	return nil
}
