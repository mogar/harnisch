package tool

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"sync"
)

// lineRange is a span of 1-based line numbers, both ends included.
type lineRange struct{ from, to int }

// seenView is what one tool call showed the model of a file, in the line numbers of the file's current
// contents.
type seenView struct {
	call  string // the tool call's ID (see WithCallID); empty if unknown
	lines []lineRange
}

// seenFile is what the model has seen of a file: the hash of the contents it read, and which lines of
// those contents each tool call showed it. Views are kept apart so the lines a call showed can be
// forgotten when its output is removed from the conversation (see ForgetCalls).
type seenFile struct {
	hash  [sha256.Size]byte
	views []seenView
}

// lines returns every line any view shows.
func (f *seenFile) lines() []lineRange {
	var out []lineRange
	for _, v := range f.views {
		for _, l := range v.lines {
			out = addRange(out, l.from, l.to)
		}
	}
	return out
}

// seenFiles maps a resolved path to what the model has seen of it.
type seenFiles struct {
	mu    sync.Mutex
	files map[string]*seenFile
}

// callIDKey is the context key for the ID of the tool call being run.
type callIDKey struct{}

// WithCallID returns a context for running the tool call with the given ID, so the tool can record
// what that call showed the model.
func WithCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callIDKey{}, id)
}

// CallID returns the ID of the tool call being run, as set by WithCallID, or "" if unknown.
func CallID(ctx context.Context) string {
	id, _ := ctx.Value(callIDKey{}).(string)
	return id
}

// markSeen records that tool call call showed the model lines from-to of path, whose contents are
// data. What it saw of a different version of the file is forgotten. from > to records only the
// contents.
func (r *Root) markSeen(path string, data []byte, call string, from, to int) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	h := sha256.Sum256(data)
	f := r.seen.files[path]
	if f == nil || f.hash != h {
		f = &seenFile{hash: h}
		r.seen.files[path] = f
	}
	f.views = append(f.views, seenView{call: call, lines: addRange(nil, from, to)})
}

// markEdited records that path was changed by edits (spans, in the old contents' line numbers) to
// data, by tool call call, which showed the model the lines shown (in the new line numbers). Lines
// other calls showed move to their new numbers; lines the edits replaced drop out of those views,
// since the model saw them only as they were.
func (r *Root) markEdited(path string, data []byte, spans []editSpan, call string, shown []lineRange) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	f := &seenFile{hash: sha256.Sum256(data)}
	if old := r.seen.files[path]; old != nil {
		for _, v := range old.views {
			if lines := shiftSeen(v.lines, spans); len(lines) > 0 {
				f.views = append(f.views, seenView{call: v.call, lines: lines})
			}
		}
	}
	f.views = append(f.views, seenView{call: call, lines: shown})
	r.seen.files[path] = f
}

// markWritten records that tool call call wrote data to path. The model wrote every line, so it knows
// them all.
func (r *Root) markWritten(path string, data []byte, call string) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	r.seen.files[path] = &seenFile{
		hash:  sha256.Sum256(data),
		views: []seenView{{call: call, lines: addRange(nil, 1, len(splitLines(string(data))))}},
	}
}

// seenLines returns the lines of path the model has seen.
func (r *Root) seenLines(path string) []lineRange {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	if f := r.seen.files[path]; f != nil {
		return f.lines()
	}
	return nil
}

// ForgetSeen forgets every file the model has read, e.g. when a new conversation starts.
func (r *Root) ForgetSeen() {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	r.seen.files = make(map[string]*seenFile)
}

// ForgetCalls forgets what the given tool calls showed the model, for when their output is removed
// from the conversation. A file of which nothing is left counts as not read.
func (r *Root) ForgetCalls(ids []string) {
	if len(ids) == 0 {
		return
	}
	forget := make(map[string]bool, len(ids))
	for _, id := range ids {
		forget[id] = true
	}
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	for path, f := range r.seen.files {
		kept := f.views[:0]
		for _, v := range f.views {
			if !forget[v.call] {
				kept = append(kept, v)
			}
		}
		f.views = kept
		if len(kept) == 0 {
			delete(r.seen.files, path)
		}
	}
}

// checkFresh returns an error unless the model has read path this session and its current contents are
// what it saw. This stops edits based on a stale or imagined view of the file.
func (r *Root) checkFresh(path string, current []byte) error {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	f := r.seen.files[path]
	if f == nil {
		return fmt.Errorf("%s has not been read this session (or what was read has been removed from the "+
			"conversation to save room); call read_file on it before modifying it", path)
	}
	if f.hash != sha256.Sum256(current) {
		return fmt.Errorf("%s changed since it was last read; call read_file again before modifying it", path)
	}
	return nil
}

// checkSeen returns an error unless the model has been shown every line from-to of path. A large file
// is read in parts, and an edit must not touch lines the model never saw.
func (r *Root) checkSeen(path string, from, to int) error {
	if from > to {
		return nil
	}
	for _, l := range r.seenLines(path) {
		if l.from <= from && to <= l.to {
			return nil
		}
	}
	return fmt.Errorf("lines %d-%d of %s have not all been read; call read_file with offset=%d and limit=%d before modifying them",
		from, to, path, from, to-from+1)
}

// addRange adds from-to to a sorted list of ranges, merging it with ranges it overlaps or touches.
func addRange(ranges []lineRange, from, to int) []lineRange {
	if from > to {
		return ranges
	}
	n := lineRange{from, to}
	out := make([]lineRange, 0, len(ranges)+1)
	for _, r := range ranges {
		if r.to+1 < n.from || n.to+1 < r.from {
			out = append(out, r) // disjoint
			continue
		}
		n.from, n.to = min(n.from, r.from), max(n.to, r.to)
	}
	out = append(out, n)
	sort.Slice(out, func(i, j int) bool { return out[i].from < out[j].from })
	return out
}

// editSpan is one replacement made by an edit: it covered lines from-to of the old contents and
// changed the file's line count by delta. An edit's spans are in order.
type editSpan struct{ from, to, delta int }

// shiftSeen maps line ranges of a file's old contents onto its contents after edits: lines before or
// after a span keep their text and move by the deltas of the spans before them, and lines a span
// replaced are dropped.
func shiftSeen(ranges []lineRange, spans []editSpan) []lineRange {
	var out []lineRange
	for _, r := range ranges {
		cur, shift := r.from, 0 // cur: the first line of r not yet mapped
		for _, s := range spans {
			if s.from > r.to {
				break // this and later spans come after the range
			}
			if s.to >= cur {
				if s.from > cur {
					out = addRange(out, cur+shift, s.from-1+shift) // the unchanged lines before s
				}
				cur = s.to + 1
			}
			shift += s.delta
		}
		if cur <= r.to {
			out = addRange(out, cur+shift, r.to+shift)
		}
	}
	return out
}
