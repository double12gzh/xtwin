package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const agentRuntimeOverridesMigrationErrMsg = "sqlite agent_runtime_overrides migration failed"

var _ AgentRuntimeOverrideStore = (*Store)(nil)

func migrateAgentRuntimeOverridesTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationAgentRuntimeOverrides, agentRuntimeOverridesMigrationErrMsg)
}

// NormalizeAutoReplyOverride normalizes a runtime auto_reply override token ("true", "false", or "" for reset/inherit).
func NormalizeAutoReplyOverride(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "reset", "inherit", "clear", "default":
		return AutoReplyOverrideInherit, true
	case "true", "on", "1", "yes":
		return AutoReplyOverrideTrue, true
	case "false", "off", "0", "no":
		return AutoReplyOverrideFalse, true
	default:
		return "", false
	}
}

// ListAgentRuntimeOverrides returns all persisted per-agent runtime overrides ordered by agent_name.
func (s *Store) ListAgentRuntimeOverrides(ctx context.Context) ([]AgentRuntimeOverride, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT agent_name, auto_reply, updated_at, updated_by FROM agent_runtime_overrides ORDER BY agent_name ASC`)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("list agent runtime overrides failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	var out []AgentRuntimeOverride
	for rows.Next() {
		var item AgentRuntimeOverride
		if scanErr := rows.Scan(&item.AgentName, &item.AutoReply, &item.UpdatedAt, &item.UpdatedBy); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("scan agent runtime override failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("iterate agent runtime overrides failed").Wrap(err)
	}
	return out, nil
}

// GetAgentRuntimeOverride fetches the persisted runtime override for agentName (case-sensitive canonical name).
func (s *Store) GetAgentRuntimeOverride(ctx context.Context, agentName string) (AgentRuntimeOverride, bool, error) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return AgentRuntimeOverride{}, false, nil
	}
	db, err := s.openDB()
	if err != nil {
		return AgentRuntimeOverride{}, false, err
	}
	var item AgentRuntimeOverride
	err = db.QueryRowContext(
		ctx,
		`SELECT agent_name, auto_reply, updated_at, updated_by FROM agent_runtime_overrides WHERE LOWER(agent_name) = LOWER(?) LIMIT 1`,
		name,
	).Scan(&item.AgentName, &item.AutoReply, &item.UpdatedAt, &item.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentRuntimeOverride{}, false, nil
	}
	if err != nil {
		return AgentRuntimeOverride{}, false, errcode.ErrInternal.WithMsg("get agent runtime override failed").Wrap(err)
	}
	return item, true, nil
}

// SetAgentAutoReplyOverride persists or clears a runtime auto_reply override for agentName.
func (s *Store) SetAgentAutoReplyOverride(ctx context.Context, agentName, autoReply, actor string) (AgentRuntimeOverride, error) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return AgentRuntimeOverride{}, errcode.ErrParamMissing.WithMsg("agent_name is required")
	}
	normVal, ok := NormalizeAutoReplyOverride(autoReply)
	if !ok {
		return AgentRuntimeOverride{}, errcode.ErrParamInvalid.WithMsg("auto_reply override must be true, false, or inherit/reset")
	}
	db, err := s.openDB()
	if err != nil {
		return AgentRuntimeOverride{}, err
	}
	now := nowRFC3339()
	cleanActor := strings.TrimSpace(actor)
	if normVal == AutoReplyOverrideInherit {
		if _, err := db.ExecContext(ctx, `DELETE FROM agent_runtime_overrides WHERE LOWER(agent_name) = LOWER(?)`, name); err != nil {
			return AgentRuntimeOverride{}, errcode.ErrInternal.WithMsg("clear agent runtime override failed").Wrap(err)
		}
		return AgentRuntimeOverride{
			AgentName: name,
			AutoReply: AutoReplyOverrideInherit,
			UpdatedAt: now,
			UpdatedBy: cleanActor,
		}, nil
	}
	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO agent_runtime_overrides (agent_name, auto_reply, updated_at, updated_by)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(agent_name) DO UPDATE SET
		   auto_reply = excluded.auto_reply,
		   updated_at = excluded.updated_at,
		   updated_by = excluded.updated_by`,
		name, normVal, now, cleanActor,
	); err != nil {
		return AgentRuntimeOverride{}, errcode.ErrInternal.WithMsg("upsert agent runtime override failed").Wrap(err)
	}
	return AgentRuntimeOverride{
		AgentName: name,
		AutoReply: normVal,
		UpdatedAt: now,
		UpdatedBy: cleanActor,
	}, nil
}
