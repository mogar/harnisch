package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/termsafe"
)

// sessionRecorder connects the agent to the store: it saves messages and writes the audit log. The
// session row is created on the first write, so starting and quitting without a turn leaves nothing
// behind.
type sessionRecorder struct {
	store *store.Store
	root  string
	id    string
}

func (r *sessionRecorder) ensure(ctx context.Context) error {
	if r.id != "" {
		return nil
	}
	id, err := r.store.Create(ctx, r.root)
	if err != nil {
		return err
	}
	r.id = id
	return nil
}

func (r *sessionRecorder) Record(ctx context.Context, firstSeq int, msgs []chat.Message, usage []agent.UsageRecord) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	rows := make([]store.Usage, len(usage))
	for i, u := range usage {
		rows[i] = store.Usage{
			Provider: u.Provider, Model: u.Model,
			InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
		}
	}
	return r.store.Append(ctx, r.id, firstSeq, msgs, rows)
}

// auditAccess is how an access is stored in the audit log.
type auditAccess struct {
	Op     string `json:"op"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func (r *sessionRecorder) Audit(ctx context.Context, rec agent.AuditRecord) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	acc := make([]auditAccess, len(rec.Accesses))
	for i, a := range rec.Accesses {
		acc[i] = auditAccess{Op: a.Op.String(), Path: a.Path, Detail: a.Detail}
	}
	accJSON, err := json.Marshal(acc)
	if err != nil {
		return err
	}
	return r.store.AddAudit(ctx, store.AuditEntry{
		SessionID:   r.id,
		ProjectRoot: r.root,
		Event:       store.AuditDecision,
		Tool:        rec.Tool,
		ToolUseID:   rec.ToolUseID,
		Input:       rec.Input,
		Accesses:    accJSON,
		Allowed:     rec.Verdict.Allowed,
		Basis:       string(rec.Verdict.Basis),
		Reason:      rec.Verdict.Reason,
	})
}

// grantStore gives the permissions engine the workspace's saved grants.
type grantStore struct {
	rec *sessionRecorder
}

func (g *grantStore) Grants(ctx context.Context) ([]permissions.Grant, error) {
	rows, err := g.rec.store.Grants(ctx, g.rec.root)
	if err != nil {
		return nil, err
	}
	var out []permissions.Grant
	for _, r := range rows {
		op, ok := permissions.ParseOp(r.Op)
		if !ok {
			continue // written by a newer build; ignoring it only means asking again
		}
		out = append(out, permissions.Grant{Tool: r.Tool, Op: op})
	}
	return out, nil
}

func (g *grantStore) SaveGrant(ctx context.Context, gr permissions.Grant) error {
	return g.rec.store.SaveGrant(ctx, g.rec.root, gr.Tool, gr.Op.String())
}

func (g *grantStore) RevokeGrants(ctx context.Context, tool string) (int, error) {
	return g.rec.store.RevokeGrants(ctx, g.rec.root, g.rec.id, tool)
}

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
		session := e.SessionID
		if session == "" {
			session = strings.Repeat("-", 16)
		}
		if e.Event == store.AuditRevoke {
			what := e.Tool
			if what == "" {
				what = "all tools"
			}
			fmt.Printf("%s  %s  revoke  saved grants for %s\n", when, session, what)
			continue
		}
		verdict := "deny "
		if e.Allowed {
			verdict = "allow"
		}
		var acc []auditAccess
		json.Unmarshal(e.Accesses, &acc)
		parts := make([]string, len(acc))
		for i, a := range acc {
			parts[i] = strings.TrimSpace(a.Op + " " + termsafe.Strict(a.Path))
			if a.Detail != "" {
				parts[i] += fmt.Sprintf(" %q", a.Detail)
			}
		}
		line := fmt.Sprintf("%s  %s  %s  %-13s %s (%s)", when, session, verdict, e.Basis, termsafe.Strict(e.Tool), strings.Join(parts, ", "))
		if e.Reason != "" {
			line += ": " + termsafe.Strict(e.Reason)
		}
		fmt.Println(line)
	}
	return nil
}

func printGrants(grants []permissions.GrantInfo) {
	if len(grants) == 0 {
		fmt.Println("no grants; tools ask before writing")
		return
	}
	for _, g := range grants {
		scope := "this session"
		if g.Saved {
			scope = "saved for this workspace"
		}
		fmt.Printf("%-16s %-6s %s\n", g.Tool, g.Op, scope)
	}
	fmt.Println("/revoke <tool> or /revoke all removes grants.")
}

func revoke(ctx context.Context, e *permissions.Engine, arg string) {
	if arg == "" {
		fmt.Println("usage: /revoke <tool> or /revoke all")
		return
	}
	tool := arg
	if arg == "all" {
		tool = ""
	}
	n, err := e.Revoke(ctx, tool)
	if err != nil {
		fmt.Printf("revoked %d grant(s) for this session, but the saved ones may remain: %v\n", n, err)
		return
	}
	fmt.Printf("revoked %d grant(s)\n", n)
}
