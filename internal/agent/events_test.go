package agent

import "strings"

// eventLog records the events an agent reports.
type eventLog struct{ events []Event }

// record makes a report its events to a new log.
func record(a *Agent) *eventLog {
	l := &eventLog{}
	a.Events = func(e Event) { l.events = append(l.events, e) }
	return l
}

// joined returns the Text of the events of kind: streamed text as one string, other kinds one per line.
func (l *eventLog) joined(kind EventKind) string {
	var parts []string
	for _, e := range l.events {
		if e.Kind == kind {
			parts = append(parts, e.Text)
		}
	}
	if kind == EventText || kind == EventThinking {
		return strings.Join(parts, "")
	}
	return strings.Join(parts, "\n")
}

// kinds returns the kinds of the events, in order, leaving out streamed text and thinking.
func (l *eventLog) kinds() []EventKind {
	var out []EventKind
	for _, e := range l.events {
		if e.Kind != EventText && e.Kind != EventThinking {
			out = append(out, e.Kind)
		}
	}
	return out
}
