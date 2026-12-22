package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// lockName is the file inside data_dir whose existence means another orc.man
// already has that data dir open. Conversations are append-only logs, so two
// servers writing the same directory is corruption, not a feature.
const lockName = "orc.man.lock"

// openDataDir creates the data dir 0700 when it is not there and takes the lock
// in it, returning the resolved absolute path it opened and a func that removes
// the lock on clean exit.
//
// A second server on the same data dir refuses to start: the error names the pid
// recorded in the lock rather than this process quietly working on the same
// conversations. The lock is not stolen even when that pid is gone, because a
// pid proves little across hosts sharing a volume; a human removes the file.
//
// The directory is resolved before the lock is taken, because the lock guards a
// directory and not a spelling of it: a symlinked data dir, or a volume mounted
// twice, is one directory and must be one lock. EvalSymlinks leaves a relative
// path relative, so the path is made absolute first and resolved second.
func openDataDir(dir string) (string, func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	opened, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	path := filepath.Join(opened, lockName)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", nothing, fmt.Errorf(
				"data dir %s is already open: lock %s holds pid %s; if that process is gone, remove the lock file",
				opened, path, lockPID(path))
		}
		return "", nothing, fmt.Errorf("lock %s: %w", path, err)
	}
	if _, err := fmt.Fprintf(f, "%d\n", os.Getpid()); err != nil {
		f.Close()
		os.Remove(path)
		return "", nothing, fmt.Errorf("lock %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", nothing, fmt.Errorf("lock %s: %w", path, err)
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("remove lock %s: %v", path, err)
			}
		})
	}
	return opened, release, nil
}

// lockPID reports the pid written in the lock file, or "unknown" when the file
// cannot be read or holds nothing: the server that wrote it died mid-write.
func lockPID(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	line, _, _ := strings.Cut(string(body), "\n")
	if line = strings.TrimSpace(line); line != "" {
		return line
	}
	return "unknown"
}

func nothing() {}
