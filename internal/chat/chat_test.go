package chat

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestMessageRoundTrip(t *testing.T) {
	m := Message{
		Role: RoleAssistant, Provider: "p", Model: "m",
		Blocks: []Block{
			Text{Text: "hello"},
			Thinking{Text: "hmm", Raw: json.RawMessage(`{"signature":"abc=="}`)},
			ToolUse{ID: "1", Name: "grep", Input: json.RawMessage(`{"pattern":"x"}`)},
			ToolResult{ID: "1", Name: "grep", Content: "no", IsError: true},
			Opaque{Provider: "p", Type: "fallback", Raw: json.RawMessage(`{"a":1}`)},
			Compaction{Summary: "s", KeepFrom: 3},
		},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var got Message
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, m) {
		t.Errorf("round trip:\n got %+v\nwant %+v", got, m)
	}
}

func TestUnmarshalRejectsBadBlocks(t *testing.T) {
	for _, in := range []string{
		`{"role":"user","blocks":[{"kind":"hologram","data":{}}]}`,
		`{"role":"user","blocks":[{"kind":"text","data":{"text":5}}]}`,
		`{"role":"user","blocks":7}`,
	} {
		var m Message
		if err := json.Unmarshal([]byte(in), &m); err == nil {
			t.Errorf("Unmarshal(%s) succeeded", in)
		}
	}
}

func TestMessageAccessors(t *testing.T) {
	m := Message{Blocks: []Block{
		Text{Text: "a"}, ToolUse{ID: "1"}, Thinking{Text: "no"}, Text{Text: "b"}, ToolUse{ID: "2"},
	}}
	if got := m.TextContent(); got != "ab" {
		t.Errorf("TextContent = %q", got)
	}
	if got := m.ToolUses(); len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Errorf("ToolUses = %+v", got)
	}
}
