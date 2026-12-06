package logging

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

var _ io.Writer = (*Rotating)(nil)

func TestRotatingWritesAndRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "core.log")
	r := New(path)

	chunk := bytes.Repeat([]byte("a"), 64*1024)
	for i := 0; i < 33; i++ {
		n, err := r.Write(chunk)
		if err != nil {
			t.Fatalf("Write %d failed: %v", i, err)
		}
		if n != len(chunk) {
			t.Fatalf("Write %d wrote %d bytes, want %d", i, n, len(chunk))
		}
	}
	// Trigger rotation on next write after exceeding 2 MB.
	if _, err := r.Write([]byte("after-rotate\n")); err != nil {
		t.Fatalf("post-rotate Write failed: %v", err)
	}

	backup, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("expected rotated backup file: %v", err)
	}
	if backup.Size() <= maxLogBytes {
		t.Fatalf("backup size = %d, want > %d", backup.Size(), maxLogBytes)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed reading current log: %v", err)
	}
	if string(current) != "after-rotate\n" {
		t.Fatalf("current log = %q, want %q", string(current), "after-rotate\n")
	}
}

func TestRotatingConcurrentWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.log")
	r := New(path)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				if _, err := r.Write([]byte("log entry\n")); err != nil {
					t.Errorf("concurrent write failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	want := int64(8 * 50 * len("log entry\n"))
	if info.Size() != want {
		t.Fatalf("file size = %d, want %d", info.Size(), want)
	}
}
