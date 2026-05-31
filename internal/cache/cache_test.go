package cache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathJoinsDirAndImage(t *testing.T) {
	c := New("/tmp/uniedge-cache")
	got := c.Path("httpbingo_v1.0")
	want := "/tmp/uniedge-cache/httpbingo_v1.0"
	if got != want {
		t.Fatalf("Path: got %q want %q", got, want)
	}
}

func TestPathReturnsEvenIfMissing(t *testing.T) {
	c := New("/nonexistent/dir")
	got := c.Path("nope")
	if got == "" {
		t.Fatal("Path should return a path string even when file is missing")
	}
}

func TestHasTrueForRegularFile(t *testing.T) {
	dir := t.TempDir()
	c := New(dir)
	if err := os.WriteFile(filepath.Join(dir, "image_v1"), []byte("kernel"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if !c.Has("image_v1") {
		t.Fatal("Has should be true for existing regular file")
	}
}

func TestHasFalseForMissing(t *testing.T) {
	c := New(t.TempDir())
	if c.Has("never_created") {
		t.Fatal("Has should be false for missing file")
	}
}

func TestHasFalseForDirectory(t *testing.T) {
	dir := t.TempDir()
	c := New(dir)
	if err := os.Mkdir(filepath.Join(dir, "imagedir"), 0755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if c.Has("imagedir") {
		t.Fatal("Has should be false for a directory entry")
	}
}
