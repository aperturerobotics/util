package fsutil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestCloneFile checks that a clone holds src's bytes with the requested
// permissions and src's modification time, stays independent of src, and refuses a symlink or an existing
// destination.
func TestCloneFile(t *testing.T) {
	// Write a source file and clone it.
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("shared bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}
	err := CloneFile(dst, src, 0o755)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("filesystem cannot clone: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}

	// The clone holds the source's bytes with the requested permissions.
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("clone mode %v, want 0755", info.Mode().Perm())
	}
	if !info.ModTime().Equal(old) {
		t.Fatalf("clone mtime %v, want %v", info.ModTime(), old)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, []byte("shared bytes")) {
		t.Fatalf("clone bytes %q, %v", got, err)
	}

	// A write to the clone leaves the source unchanged.
	if err := os.WriteFile(dst, []byte("private edit"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(src)
	if err != nil || !bytes.Equal(got, []byte("shared bytes")) {
		t.Fatalf("source bytes %q after clone edit, %v", got, err)
	}

	// An existing destination and a symlink source are refused.
	if err := CloneFile(dst, src, 0o644); err == nil {
		t.Fatal("clone over an existing file succeeded")
	}
	link, linkDst := filepath.Join(dir, "link"), filepath.Join(dir, "link-dst")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := CloneFile(linkDst, link, 0o644); err == nil {
		t.Fatal("clone of a symlink succeeded")
	}
	if _, err := os.Lstat(linkDst); !os.IsNotExist(err) {
		t.Fatalf("refused clone left %s: %v", linkDst, err)
	}
}
