package tool

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// Previews show the user what a write will change before they approve it (permissions.Access.Preview).
// Every line of a file is marked with "+ " (added), "- " (removed) or "  " (kept), so a line in
// parentheses, which is the harness's own, can't be imitated by a file's contents. Nothing that changes is
// ever left out.

const (
	// previewContext is how many unchanged lines are shown on each side of a change to a whole file.
	previewContext = 3
	// maxPreviewOld is the largest existing file compared with what would replace it.
	maxPreviewOld = 4 << 20
)

// previewReplace shows a replacement of oldText by newText. It comes from the call alone, so the file
// isn't read before the user has approved.
func previewReplace(oldText, newText string, all bool) string {
	var oldLines, newLines []string
	if strings.HasSuffix(oldText, "\n") && strings.HasSuffix(newText, "\n") {
		oldLines, newLines = splitLines(oldText), splitLines(newText)
	} else {
		// Keep the empty string after a final newline, so that joining or splitting a line shows.
		oldLines = strings.Split(oldText, "\n")
		if newText != "" {
			newLines = strings.Split(newText, "\n")
		}
	}
	out := diffLines(oldLines, newLines, len(oldLines))
	if all {
		out = "(everywhere this occurs in the file)\n" + out
	}
	return out
}

// previewWrite shows what writing contents to path will do. An existing file is compared only if the model
// has read it. Otherwise the write will be refused, and the file's contents, which may be secret, are
// nobody's business yet.
func (r *Root) previewWrite(path, contents string) string {
	all := "(an empty file)"
	if contents != "" {
		all = marked("+ ", splitLines(contents))
		if !strings.HasSuffix(contents, "\n") {
			all += "\n(no newline at the end of the file)"
		}
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "(new file)\n" + all
	}
	replaces := "(REPLACES the existing file, "
	if !r.hasSeen(path) {
		return replaces + "which hasn't been read; the write will be refused)\n" + all
	}
	data, err := readRegular(path, maxPreviewOld)
	if err != nil {
		return replaces + "which can't be compared: " + err.Error() + ")\n" + all
	}
	old := string(data)
	if old == contents {
		return "(the file already holds exactly this)"
	}
	oldLines, newLines := splitLines(old), splitLines(contents)
	out := replaces + fmt.Sprintf("%d lines, with %d)\n", len(oldLines), len(newLines)) +
		diffLines(oldLines, newLines, previewContext)
	if had, has := strings.HasSuffix(old, "\n"), strings.HasSuffix(contents, "\n"); had != has && contents != "" {
		if has {
			out += "\n(adds a newline at the end of the file)"
		} else {
			out += "\n(removes the newline at the end of the file)"
		}
	}
	return out
}

// hasSeen reports whether the model has read any version of path.
func (r *Root) hasSeen(path string) bool {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	return r.seen.files[path] != nil
}

// errTooLarge says that a file is over readRegular's limit.
var errTooLarge = errors.New("it is too large")

// readRegular reads a regular file of at most limit bytes. The file tools read everything through it: what
// is at a path is up to the project, and a pipe would block where Ctrl-C can't reach, while a device or a
// huge (perhaps sparse) file would fill memory.
func readRegular(path string, limit int64) ([]byte, error) {
	// Non-blocking, so that opening a FIFO doesn't wait for a writer; regular files ignore it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch {
	case info.IsDir():
		return nil, errors.New("it is a directory, not a file")
	case !info.Mode().IsRegular():
		return nil, errors.New("it isn't a regular file")
	case info.Size() > limit:
		return nil, errTooLarge
	}
	// The size isn't the last word: the file may be growing, and those in /proc claim to be empty.
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, nil
}

// diffLines shows the change from old to new as one block: everything between the first and the last line
// that differ, with up to context of the unchanged lines on each side.
func diffLines(old, new []string, context int) string {
	start := 0
	for start < len(old) && start < len(new) && old[start] == new[start] {
		start++
	}
	end := 0 // lines the same at the end
	for end < len(old)-start && end < len(new)-start && old[len(old)-1-end] == new[len(new)-1-end] {
		end++
	}
	var parts []string
	add := func(mark string, lines []string) {
		if len(lines) > 0 {
			parts = append(parts, marked(mark, lines))
		}
	}
	skipped := func(n int) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("(%d unchanged lines)", n))
		}
	}
	before, after := old[:start], old[len(old)-end:]
	cut := max(len(before)-context, 0)
	skipped(cut)
	add("  ", before[cut:])
	add("- ", old[start:len(old)-end])
	add("+ ", new[start:len(new)-end])
	keep := min(len(after), context)
	add("  ", after[:keep])
	skipped(len(after) - keep)
	return strings.Join(parts, "\n")
}

// marked puts mark before each line.
func marked(mark string, lines []string) string {
	return mark + strings.Join(lines, "\n"+mark)
}
