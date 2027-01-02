package safefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		limit int64
		start string
		more  bool // whether the file is longer
	}{{0, "", true}, {4, "1234", true}, {5, "12345", false}, {6, "12345", false}} {
		data, err := ReadStart(path, tt.limit)
		if string(data) != tt.start || err != nil {
			t.Errorf("ReadStart(%d) = %q, %v", tt.limit, data, err)
		}
		data, err = Read(path, tt.limit)
		if tt.more && (!errors.Is(err, ErrTooLarge) || data != nil) {
			t.Errorf("Read(%d) = %q, %v; want ErrTooLarge", tt.limit, data, err)
		}
		if !tt.more && (string(data) != tt.start || err != nil) {
			t.Errorf("Read(%d) = %q, %v", tt.limit, data, err)
		}
	}
}

// A file in /proc says it is empty, so its size can't be relied on.
func TestLimitHoldsWhateverTheSizeSays(t *testing.T) {
	const path = "/proc/self/status"
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Skip("no /proc here")
	}
	if _, err := Read(path, 10); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestOnlyRegularFiles(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(pipe, link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		pipe:        "isn't a regular file",
		link:        "isn't a regular file",
		"/dev/zero": "isn't a regular file",
		dir:         "is a directory",
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := Read(path, 10); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Read(%s): %v, want %q", path, err, want)
			}
			if _, err := ReadStart(path, 10); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("ReadStart(%s): %v, want %q", path, err, want)
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("reading %s hangs", path)
		}
	}
	if _, err := Read(filepath.Join(dir, "absent"), 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("absent: %v", err)
	}
}
