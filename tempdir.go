package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// emptyLockMaxAge protects a workspace that is between creating its lock file
// and creating its directory from a concurrent cleanup sweep.
const emptyLockMaxAge = time.Hour

// Older gickup versions passed fmt.Sprintf("<destination>-%x", time.Now()) to
// os.MkdirTemp, which appended its random digits to that hex-encoded time.
// The encoded time is at least 82 characters, plus the random suffix.
const legacyScratchMinSuffixLength = 80

// scratchWorkspace is a temporary repository copy used while mirroring or
// uploading. Its sibling .lock file stays locked for the workspace's lifetime,
// letting a later run distinguish abandoned workspaces from active ones.
type scratchWorkspace struct {
	dir  string
	lock *os.File
	once sync.Once
}

func scratchRoot() string {
	return filepath.Join(os.TempDir(), scratchRootName())
}

func newScratchDir(label string) (string, func(), error) {
	workspace, err := newScratchWorkspaceIn(scratchRoot(), label)
	if err != nil {
		return "", nil, err
	}

	return workspace.dir, workspace.Cleanup, nil
}

func newScratchWorkspaceIn(root, label string) (*scratchWorkspace, error) {
	if err := ensureScratchRoot(root); err != nil {
		return nil, err
	}

	lock, err := os.CreateTemp(root, label+"-*.lock")
	if err != nil {
		return nil, fmt.Errorf("create scratch lock: %w", err)
	}

	locked, err := tryLockFile(lock)
	if err == nil && !locked {
		err = errors.New("lock is already held")
	}
	if err != nil {
		_ = lock.Close()
		_ = os.Remove(lock.Name())

		return nil, fmt.Errorf("lock scratch workspace: %w", err)
	}

	// os.CreateTemp produced "<dir>.lock"; the workspace lives next to it.
	dir := strings.TrimSuffix(lock.Name(), ".lock")
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = unlockFile(lock)
		_ = lock.Close()
		_ = os.Remove(lock.Name())

		return nil, fmt.Errorf("create scratch directory: %w", err)
	}

	return &scratchWorkspace{dir: dir, lock: lock}, nil
}

func ensureScratchRoot(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create scratch root: %w", err)
	}

	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect scratch root: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("scratch root %s is not a directory", root)
	}

	// MkdirAll leaves existing permissions alone; tighten them so other local
	// users cannot browse partial repository copies.
	if err := os.Chmod(root, 0o700); err != nil {
		return fmt.Errorf("secure scratch root: %w", err)
	}

	return nil
}

// Cleanup removes the workspace. It is safe to call more than once and should
// be deferred immediately after creating the workspace.
func (w *scratchWorkspace) Cleanup() {
	w.once.Do(func() {
		cleanupErr := os.RemoveAll(w.dir)
		if cleanupErr != nil {
			log.Warn().
				Err(cleanupErr).
				Str("stage", "tempcleanup").
				Str("dir", w.dir).
				Msg("could not remove temporary directory; the next run will retry")
		}

		if err := unlockFile(w.lock); err != nil {
			log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", w.dir).Msg("could not unlock temporary directory")
		}
		if err := w.lock.Close(); err != nil {
			log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", w.dir).Msg("could not close temporary directory lock")
		}

		if cleanupErr == nil {
			if err := os.Remove(w.lock.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", w.lock.Name()).Msg("could not remove temporary directory lock")
			}
		}
		// If cleanup failed, keep the unlocked lock file so the next sweep
		// recognizes the abandoned workspace and retries removing it.
	})
}

// cleanupStaleScratch removes workspaces left behind when a previous gickup
// process was killed before its deferred cleanup could run. Workspaces whose
// lock is still held by a live process are left untouched.
func cleanupStaleScratch() {
	cleanupStaleScratchIn(scratchRoot())
}

// cleanupLegacyScratch removes repositories left in os.TempDir() by versions
// that created "<destination>-<hex timestamp><random>" directories directly in
// the temporary root. It runs once at startup, before any new work starts.
func cleanupLegacyScratch() {
	cleanupLegacyScratchIn(os.TempDir())
}

func cleanupLegacyScratchIn(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", root).Msg("could not scan legacy temporary directories")
		return
	}

	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !isLegacyScratchName(entry.Name()) {
			continue
		}

		dir := filepath.Join(root, entry.Name())
		if err := os.RemoveAll(dir); err != nil {
			log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", dir).Msg("could not remove legacy temporary directory; will retry on next start")
			continue
		}
		removed++
	}

	if removed > 0 {
		log.Info().Str("stage", "tempcleanup").Str("dir", root).Int("count", removed).Msg("removed legacy temporary directories")
	}
}

func isLegacyScratchName(name string) bool {
	for _, label := range [...]string{
		"s3", "azureblob", "webdav", "gitea", "gogs", "gitlab", "github",
		"onedev", "sourcehut", "frg", "radicle",
	} {
		suffix, ok := strings.CutPrefix(name, label+"-")
		if !ok || len(suffix) < legacyScratchMinSuffixLength {
			continue
		}

		isHex := true
		for _, c := range suffix {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				isHex = false
				break
			}
		}
		if isHex {
			return true
		}
	}

	return false
}

func cleanupStaleScratchIn(root string) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", root).Msg("could not scan stale temporary directories")
		return
	}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".lock") {
			continue
		}
		cleanupStaleScratchEntry(root, name, entry)
	}
}

func cleanupStaleScratchEntry(root, lockName string, entry os.DirEntry) {
	lockPath := filepath.Join(root, lockName)
	lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		// Another sweep may have removed the same abandoned lock file first.
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", lockPath).Msg("could not open temporary directory lock")
		}
		return
	}
	defer func() { _ = lock.Close() }()

	locked, err := tryLockFile(lock)
	if err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", lockPath).Msg("could not check temporary directory lock")
		return
	}
	if !locked {
		return
	}

	dir := strings.TrimSuffix(lockPath, ".lock")
	if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
		// A new workspace creates its lock file just before its directory. Keep
		// fresh lock-only files so a concurrent sweep cannot unlink the lock
		// between those two calls; older ones are crash leftovers.
		info, infoErr := entry.Info()
		if infoErr != nil || time.Since(info.ModTime()) < emptyLockMaxAge {
			_ = unlockFile(lock)
			return
		}
	} else if statErr != nil {
		log.Warn().Err(statErr).Str("stage", "tempcleanup").Str("dir", dir).Msg("could not inspect stale temporary directory")
		_ = unlockFile(lock)
		return
	} else if err := os.RemoveAll(dir); err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("dir", dir).Msg("could not remove stale temporary directory; will retry on the next run")
		_ = unlockFile(lock)
		return
	}

	// Remove the lock after closing it: Windows cannot delete an open file.
	if err := unlockFile(lock); err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", lockPath).Msg("could not unlock stale temporary directory")
		return
	}
	if err := lock.Close(); err != nil {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", lockPath).Msg("could not close stale temporary directory lock")
		return
	}
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn().Err(err).Str("stage", "tempcleanup").Str("lock", lockPath).Msg("could not remove stale temporary directory lock")
	}
}
