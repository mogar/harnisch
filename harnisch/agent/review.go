package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/lineedit"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/session"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/termsafe"
)

// runMCPReview asks the user about each MCP server and each thing it would show the model.
func runMCPReview(ctx context.Context, cfg config.Config, root string, st *store.Store, in permissions.LineReader, out io.Writer) error {
	fmt.Fprintln(out, "What you approve here is sent to the model in every request, so look for text that tries to direct it.")
	saved, err := session.ReviewMCP(ctx, cfg, root, st,
		func(it session.MCPItem) (bool, error) { return askMCPItem(in, out, it) },
		func(msg string) { fmt.Fprintf(out, "\n%s\n", termsafe.Strict(msg)) })
	if errors.Is(err, lineedit.ErrInterrupt) || errors.Is(err, io.EOF) {
		return errors.New("review stopped; nothing was saved for the server you were on")
	}
	if err != nil {
		return err
	}
	if saved == 0 {
		fmt.Fprintln(out, "\nNothing was reviewed.")
		return nil
	}
	fmt.Fprintln(out, "\nDone. Changes apply to sessions started from now on.")
	return nil
}

// askMCPItem shows one item and asks for a yes or no. Enter keeps an earlier decision about the same text.
func askMCPItem(in permissions.LineReader, out io.Writer, it session.MCPItem) (bool, error) {
	var question string
	switch it.Kind {
	case "launch":
		fmt.Fprintf(out, "\n=== MCP server %s ===\n", it.Server)
		question = "start it, in a sandbox, and see what it offers?"
	case "instructions":
		fmt.Fprintf(out, "\n--- %s: instructions for the model (about %d tokens)\n", it.Server, it.Tokens)
		question = "give the model these instructions?"
	default:
		fmt.Fprintf(out, "\n--- %s: tool %s (about %d tokens)\n", it.Server, termsafe.Strict(it.Name), it.Tokens)
		question = "offer the model this tool?"
	}
	show := func(text string) {
		for _, l := range strings.Split(text, "\n") {
			fmt.Fprintln(out, "  | "+termsafe.Strict(l))
		}
	}
	show(it.Text)
	if it.Schema != "" {
		fmt.Fprintln(out, "  input:")
		show(it.Schema)
	}
	keep := ""
	switch it.Before {
	case "changed":
		fmt.Fprintln(out, "  CHANGED since you last decided on it.")
	case "approved", "declined":
		keep = ", Enter = keep " + it.Before
	}
	for {
		line, err := in.ReadLineWithPrompt(fmt.Sprintf("%s (y/n%s) ", question, keep))
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		case "":
			if keep != "" {
				return it.Before == "approved", nil
			}
		}
		fmt.Fprintln(out, "Please answer y or n.")
	}
}
