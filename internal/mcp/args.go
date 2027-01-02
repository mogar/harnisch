package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MaxArgumentBytes is the largest input a call may have. The user is shown all of it, and it fits in the
// pipe to the server.
const MaxArgumentBytes = 32 * 1024

// Arguments checks the input of a tool call and returns it in two forms with the same meaning: compact, to
// send, and indented, for the user to judge. An object with the same key twice is refused, since the
// server may not use the one the user takes it to.
func Arguments(input json.RawMessage) (compact json.RawMessage, indented string, err error) {
	// Models give either of these to a tool that needs no input.
	if in := bytes.TrimSpace(input); len(in) == 0 || string(in) == "null" {
		input = json.RawMessage("{}")
	}
	if len(input) > MaxArgumentBytes {
		return nil, "", fmt.Errorf("the input is %d bytes, and the most is %d; split the work into smaller calls", len(input), MaxArgumentBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber() // keeps numbers as they were written
	var out bytes.Buffer
	tok, err := dec.Token()
	if err != nil {
		return nil, "", fmt.Errorf("invalid input: %w", err)
	}
	if tok != json.Delim('{') {
		return nil, "", errors.New("the input must be a JSON object")
	}
	if err := copyValue(dec, tok, &out); err != nil {
		return nil, "", fmt.Errorf("invalid input: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, "", errors.New("invalid input: there is more after the JSON object")
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out.Bytes(), "", "  "); err != nil {
		return nil, "", fmt.Errorf("invalid input: %w", err)
	}
	return out.Bytes(), pretty.String(), nil
}

// copyValue writes the value that starts with tok, reading the rest of it from dec.
func copyValue(dec *json.Decoder, tok json.Token, out *bytes.Buffer) error {
	delim, ok := tok.(json.Delim)
	if !ok {
		return writeScalar(tok, out)
	}
	out.WriteString(delim.String())
	seen := make(map[string]bool)
	for first := true; ; first = false {
		tok, err := dec.Token()
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		if tok == json.Delim('}') || tok == json.Delim(']') {
			out.WriteString(tok.(json.Delim).String())
			return nil
		}
		if !first {
			out.WriteByte(',')
		}
		if delim == '{' {
			key := tok.(string) // the decoder allows nothing else here
			if seen[key] {
				return fmt.Errorf("the key %q is given twice", key)
			}
			seen[key] = true
			if err := writeScalar(key, out); err != nil {
				return err
			}
			out.WriteByte(':')
			if tok, err = dec.Token(); err != nil {
				return err
			}
		}
		if err := copyValue(dec, tok, out); err != nil {
			return err
		}
	}
}

func writeScalar(v any, out *bytes.Buffer) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false) // the user reads this
	if err := enc.Encode(v); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1) // the newline Encode adds
	return nil
}
