package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mogar/harnisch/internal/session"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/termsafe"
)

func printSessions(ctx context.Context, st *store.Store, root string) error {
	sessions, err := st.List(ctx, root, 20)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Printf("no saved sessions for %s\n", root)
		return nil
	}
	for _, s := range sessions {
		fmt.Printf("%s  %s  %3d msgs  %s\n", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), s.Messages, s.Title)
	}
	return nil
}

func printAudit(ctx context.Context, st *store.Store, root string, limit int) error {
	entries, err := st.Audit(ctx, root, limit)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Printf("no permission decisions recorded for %s\n", root)
		return nil
	}
	for _, e := range entries {
		when := e.CreatedAt.Local().Format("2006-01-02 15:04:05")
		sid := e.SessionID
		if sid == "" {
			sid = strings.Repeat("-", 16)
		}
		if e.Event == store.AuditRevoke {
			what := e.Tool
			if what == "" {
				what = "all tools"
			}
			fmt.Printf("%s  %s  revoke  saved grants for %s\n", when, sid, what)
			continue
		}
		verdict := "deny "
		if e.Allowed {
			verdict = "allow"
		}
		var acc []session.AuditAccess
		json.Unmarshal(e.Accesses, &acc)
		parts := make([]string, len(acc))
		for i, a := range acc {
			parts[i] = strings.TrimSpace(a.Op + " " + termsafe.Strict(a.Path))
			if a.Detail != "" {
				parts[i] += fmt.Sprintf(" %q", a.Detail)
			}
		}
		line := fmt.Sprintf("%s  %s  %s  %-13s %s (%s)", when, sid, verdict, e.Basis, termsafe.Strict(e.Tool), strings.Join(parts, ", "))
		if e.Reason != "" {
			line += ": " + termsafe.Strict(e.Reason)
		}
		fmt.Println(line)
	}
	return nil
}
