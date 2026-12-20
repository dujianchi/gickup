package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScratchWorkspaceCleansUp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	workspace, err := newScratchWorkspaceIn(root, "github")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(workspace.dir, "pack.tmp"), []byte("partial clone"), 0o600); err != nil {
		t.Fatal(err)
	}

	workspace.Cleanup()
	workspace.Cleanup() // cleanup is idempotent

	if _, err := os.Lstat(workspace.dir); !os.IsNotExist(err) {
		t.Fatalf("workspace still exists after cleanup: %v", err)
	}
	if _, err := os.Lstat(workspace.lock.Name()); !os.IsNotExist(err) {
		t.Fatalf("lock still exists after cleanup: %v", err)
	}
}

func TestStaleScratchCleanupRemovesOnlyAbandonedWorkspaces(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	active, err := newScratchWorkspaceIn(root, "gitea")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(active.Cleanup)

	abandoned, err := newScratchWorkspaceIn(root, "gitea")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned.dir, "pack.tmp"), []byte("partial clone"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate a killed process: the OS releases its lock, but its files stay.
	if err := unlockFile(abandoned.lock); err != nil {
		t.Fatal(err)
	}
	if err := abandoned.lock.Close(); err != nil {
		t.Fatal(err)
	}

	cleanupStaleScratchIn(root)

	if _, err := os.Lstat(abandoned.dir); !os.IsNotExist(err) {
		t.Fatalf("abandoned workspace was not removed: %v", err)
	}
	if _, err := os.Lstat(abandoned.lock.Name()); !os.IsNotExist(err) {
		t.Fatalf("abandoned lock was not removed: %v", err)
	}
	if _, err := os.Lstat(active.dir); err != nil {
		t.Fatalf("active workspace was removed: %v", err)
	}
	if _, err := os.Lstat(active.lock.Name()); err != nil {
		t.Fatalf("active workspace lock was removed: %v", err)
	}
}

func TestStaleScratchCleanupHandlesLockWithoutDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	lockPath := filepath.Join(root, "github-crashed.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// A fresh lock-only file may belong to a workspace another process is just
	// creating, so it must be left alone.
	cleanupStaleScratchIn(root)
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatalf("fresh lock-only file was removed: %v", err)
	}

	old := time.Now().Add(-emptyLockMaxAge - time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	cleanupStaleScratchIn(root)
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("old lock-only file was not removed: %v", err)
	}
}

func legacyScratchName(label string) string {
	return fmt.Sprintf("%s-%x", label, time.Now()) + "123456789"
}

func TestLegacyScratchCleanupRemovesOnlyOldGickupDirectories(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacy := []string{legacyScratchName("github"), legacyScratchName("frg")}
	for _, name := range legacy {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pack.tmp"), []byte("partial clone"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	keep := []string{
		"github-keep",
		"gitea-1234567890",
		"gickup-1000",
		legacyScratchName("unknown-destination"),
		"radicle-" + strings.Repeat("z", legacyScratchMinSuffixLength),
	}
	for _, name := range keep {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cleanupLegacyScratchIn(root)

	for _, name := range legacy {
		if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("legacy directory %q was not removed: %v", name, err)
		}
	}
	for _, name := range keep {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatalf("unrelated directory %q was removed: %v", name, err)
		}
	}
}
