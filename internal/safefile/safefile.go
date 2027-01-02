// Package safefile reads files whose path, or what is at it, was chosen by someone else: the model, or
// whoever wrote the project in the workspace. Opening a pipe there would block where Ctrl-C can't reach, and
// reading a device or a huge (perhaps sparse) file would fill memory.
//
// It doesn't decide whether a file may be read, and it follows symlinks: resolve and check the path first.
package safefile

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// ErrTooLarge says that a file is over Read's limit.
var ErrTooLarge = errors.New("it is too large")

// Read reads a regular file of at most limit bytes. A larger one is an ErrTooLarge.
func Read(path string, limit int64) ([]byte, error) {
	f, size, err := open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if size > limit {
		return nil, ErrTooLarge
	}
	// The size isn't the last word: the file may be growing, and those in /proc claim to be empty.
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}

// ReadStart reads a regular file up to its first n bytes.
func ReadStart(path string, n int64) ([]byte, error) {
	f, _, err := open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// open opens a regular file and returns its size.
func open(path string) (*os.File, int64, error) {
	// Non-blocking, so that opening a pipe doesn't wait for a writer; regular files ignore it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	// Checked on the open file, so that what is checked is what is read.
	info, err := f.Stat()
	switch {
	case err != nil:
	case info.IsDir():
		err = errors.New("it is a directory, not a file")
	case !info.Mode().IsRegular():
		err = errors.New("it isn't a regular file")
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}
