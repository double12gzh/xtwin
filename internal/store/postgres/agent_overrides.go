package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

var _ store.AgentRuntimeOverrideStore = (*Store)(nil)

// ListAgentRuntimeOverrides returns all persisted per-agent runtime overrides ordered by agent_name.
func (s *Store) ListAgentRuntimeOverrides(ctx context.Context) ([]store.AgentRuntimeOverride, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent_name, auto_reply, updated_at, updated_by FROM agent_runtime_overrides ORDER BY agent_name ASC`)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres list agent runtime overrides failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	var out []store.AgentRuntimeOverride
	for rows.Next() {
		var item store.AgentRuntimeOverride
		if scanErr := rows.Scan(&item.AgentName, &item.AutoReply, &item.UpdatedAt, &item.UpdatedBy); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("postgres scan agent runtime override failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres iterate agent runtime overrides failed").Wrap(err)
	}
	return out, nil
}

// GetAgentRuntimeOverride fetches the persisted runtime override for agentName.
func (s *Store) GetAgentRuntimeOverride(ctx context.Context, agentName string) (store.AgentRuntimeOverride, bool, error) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return store.AgentRuntimeOverride{}, false, nil
	}
	var item store.AgentRuntimeOverride
	err := s.db.QueryRowContext(
		ctx,
		`SELECT agent_name, auto_reply, updated_at, updated_by FROM agent_runtime_overrides WHERE LOWER(agent_name) = LOWER($1) LIMIT 1`,
		name,
	).Scan(&item.AgentName, &item.AutoReply, &item.UpdatedAt, &item.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AgentRuntimeOverride{}, false, nil
	}
	if err != nil {
		return store.AgentRuntimeOverride{}, false, errcode.ErrInternal.WithMsg("postgres get agent runtime override failed").Wrap(err)
	}
	return item, true, nil
}

// SetAgentAutoReplyOverride persists or clears a runtime auto_reply override for agentName.
func (s *Store) SetAgentAutoReplyOverride(ctx context.Context, agentName, autoReply, actor string) (store.AgentRuntimeOverride, error) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return store.AgentRuntimeOverride{}, errcode.ErrParamMissing.WithMsg("agent_name is required")
	}
	normVal, ok := store.NormalizeAutoReplyOverride(autoReply)
	if !ok {
		return store.AgentRuntimeOverride{}, errcode.ErrParamInvalid.WithMsg("auto_reply override must be true, false, or inherit/reset")
	}
	now := nowRFC3339()
	cleanActor := strings.TrimSpace(actor)
	if normVal == store.AutoReplyOverrideInherit {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_runtime_overrides WHERE LOWER(agent_name) = LOWER($1)`, name); err != nil {
			return store.AgentRuntimeOverride{}, errcode.ErrInternal.WithMsg("postgres clear agent runtime override failed").Wrap(err)
		}
		return store.AgentRuntimeOverride{
			AgentName: name,
			AutoReply: store.AutoReplyOverrideInherit,
			UpdatedAt: now,
			UpdatedBy: cleanActor,
		}, nil
	}
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO agent_runtime_overrides (agent_name, auto_reply, updated_at, updated_by)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (agent_name) DO UPDATE SET
		   auto_reply = EXCLUDED.auto_reply,
		   updated_at = EXCLUDED.updated_at,
		   updated_by = EXCLUDED.updated_by`,
		name, normVal, now, cleanActor,
	); err != nil {
		return store.AgentRuntimeOverride{}, errcode.ErrInternal.WithMsg("postgres upsert agent runtime override failed").Wrap(err)
	}
	return store.AgentRuntimeOverride{
		AgentName: name,
		AutoReply: normVal,
		UpdatedAt: now,
		UpdatedBy: cleanActor,
	}, nil
}
