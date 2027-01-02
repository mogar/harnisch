package tool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mogar/harnisch/internal/safefile"
)

// splitLines splits text into lines. A final newline ends the last line rather than starting another.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// maxFileBytes is the largest file the model can read or edit. A read holds the whole file in memory, since
// edits are checked against all of its contents.
const maxFileBytes = 10 << 20

// readFile reads a file for the model to see or edit.
func readFile(path string) ([]byte, error) {
	data, err := safefile.Read(path, maxFileBytes)
	if errors.Is(err, safefile.ErrTooLarge) {
		return nil, fmt.Errorf("it is over %d MB, the most the file tools can handle; search it with grep, or take the "+
			"part you need with a command such as sed -n or tail if you have the bash tool", maxFileBytes>>20)
	}
	return data, err
}

// writeAtomic replaces path's contents with data, keeping an existing file's permission bits. The data
// goes to a temporary file in the same directory that is then renamed over path, so a crash or a full
// disk never leaves the file half-written.
func writeAtomic(path string, data []byte) (err error) {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".harnisch-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	// Make the rename itself durable. Not every filesystem can sync a directory, so errors are ignored.
	if d, derr := os.Open(dir); derr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}
