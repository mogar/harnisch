package session

import (
	"context"
	"encoding/json"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/store"
)

// recorder connects an agent to the store: it saves messages and writes the audit log. The session row
// is created on the first write, so starting and quitting without a turn leaves nothing behind.
//
// A subagent's recorder has a parent, the recorder of the session that started it; its session is
// created as a child of the parent's, linked to the tool call parentCall.
type recorder struct {
	store      *store.Store
	root       string
	id         string
	parent     *recorder
	parentCall string
}

func (r *recorder) ensure(ctx context.Context) error {
	if r.id != "" {
		return nil
	}
	var id string
	var err error
	if r.parent != nil {
		// The subagent runs before the parent's tool call is saved, so the parent may not exist yet.
		if err := r.parent.ensure(ctx); err != nil {
			return err
		}
		id, err = r.store.CreateChild(ctx, r.parent.id, r.parentCall)
	} else {
		id, err = r.store.Create(ctx, r.root)
	}
	if err != nil {
		return err
	}
	r.id = id
	return nil
}

func (r *recorder) Record(ctx context.Context, firstSeq int, msgs []chat.Message, usage []agent.UsageRecord) error {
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

// AuditAccess is how an access is stored in the audit log (store.AuditEntry.Accesses holds a JSON list
// of them).
type AuditAccess struct {
	Op     string `json:"op"`
	Path   string `json:"path,omitempty"`
	Target string `json:"target,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func (r *recorder) Audit(ctx context.Context, rec agent.AuditRecord) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	acc := make([]AuditAccess, len(rec.Accesses))
	for i, a := range rec.Accesses {
		acc[i] = AuditAccess{Op: a.Op.String(), Path: a.Path, Target: a.Target, Detail: a.Detail}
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
	rec *recorder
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
