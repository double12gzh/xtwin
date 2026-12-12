-- name: GetAgentSession :one
SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at, instructions_hash
FROM agent_sessions
WHERE session_key = $1;

-- name: UpsertAgentSession :exec
INSERT INTO agent_sessions (session_key, executor, agent_name, session_id, cwd, instructions_hash, turn_count, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, 1, $7)
ON CONFLICT (session_key) DO UPDATE SET
	executor = EXCLUDED.executor,
	agent_name = EXCLUDED.agent_name,
	session_id = EXCLUDED.session_id,
	cwd = EXCLUDED.cwd,
	instructions_hash = EXCLUDED.instructions_hash,
	turn_count = agent_sessions.turn_count + 1,
	updated_at = EXCLUDED.updated_at;

-- name: DeleteAgentSession :exec
DELETE FROM agent_sessions
WHERE session_key = $1;

-- name: DeleteAgentSessionsByPrefix :execrows
DELETE FROM agent_sessions
WHERE left(session_key, char_length($1::text)) = $1::text;

-- name: ListAgentSessions :many
SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at, instructions_hash
FROM agent_sessions
ORDER BY updated_at DESC
LIMIT $1;

-- name: GetSessionSummary :one
SELECT session_key, summary, compacted_turns, updated_at
FROM agent_session_summaries
WHERE session_key = $1;

-- name: UpsertSessionSummary :exec
INSERT INTO agent_session_summaries (session_key, summary, compacted_turns, updated_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (session_key) DO UPDATE SET
	summary = EXCLUDED.summary,
	compacted_turns = EXCLUDED.compacted_turns,
	updated_at = EXCLUDED.updated_at;

-- name: DeleteSessionSummary :exec
DELETE FROM agent_session_summaries
WHERE session_key = $1;

-- name: DeleteSessionSummariesByPrefix :exec
DELETE FROM agent_session_summaries
WHERE left(session_key, char_length($1::text)) = $1::text;

-- name: InsertSessionMessage :exec
INSERT INTO agent_session_messages (
	session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: ListRecentSessionMessages :many
SELECT id, session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
FROM (
	SELECT id, session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
	FROM agent_session_messages
	WHERE session_key = $1
	ORDER BY id DESC
	LIMIT $2
) sub
ORDER BY id ASC;

-- name: DeleteSessionMessagesBeforeID :exec
DELETE FROM agent_session_messages
WHERE session_key = $1 AND id < $2;

-- name: DeleteSessionMessagesByKey :exec
DELETE FROM agent_session_messages
WHERE session_key = $1;

-- name: DeleteSessionMessagesByPrefix :exec
DELETE FROM agent_session_messages
WHERE left(session_key, char_length($1::text)) = $1::text;
