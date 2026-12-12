-- name: GetAgentSession :one
SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at, instructions_hash
FROM agent_sessions
WHERE session_key = ?;

-- name: UpsertAgentSession :exec
INSERT INTO agent_sessions (session_key, executor, agent_name, session_id, cwd, instructions_hash, turn_count, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 1, ?)
ON CONFLICT(session_key) DO UPDATE SET
	executor = excluded.executor,
	agent_name = excluded.agent_name,
	session_id = excluded.session_id,
	cwd = excluded.cwd,
	instructions_hash = excluded.instructions_hash,
	turn_count = agent_sessions.turn_count + 1,
	updated_at = excluded.updated_at;

-- name: DeleteAgentSession :exec
DELETE FROM agent_sessions
WHERE session_key = ?;

-- name: DeleteAgentSessionsByPrefix :execrows
DELETE FROM agent_sessions
WHERE substr(session_key, 1, length(?1)) = ?1;

-- name: ListAgentSessions :many
SELECT session_key, executor, agent_name, session_id, cwd, turn_count, updated_at, instructions_hash
FROM agent_sessions
ORDER BY updated_at DESC
LIMIT ?;

-- name: GetSessionSummary :one
SELECT session_key, summary, compacted_turns, updated_at
FROM agent_session_summaries
WHERE session_key = ?;

-- name: UpsertSessionSummary :exec
INSERT INTO agent_session_summaries (session_key, summary, compacted_turns, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	summary = excluded.summary,
	compacted_turns = excluded.compacted_turns,
	updated_at = excluded.updated_at;

-- name: DeleteSessionSummary :exec
DELETE FROM agent_session_summaries
WHERE session_key = ?;

-- name: DeleteSessionSummariesByPrefix :exec
DELETE FROM agent_session_summaries
WHERE substr(session_key, 1, length(?1)) = ?1;

-- name: InsertSessionMessage :exec
INSERT INTO agent_session_messages (
	session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListRecentSessionMessages :many
SELECT id, session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
FROM (
	SELECT id, session_key, role, content, name, tool_call_id, tool_calls_json, char_count, token_estimate, created_at
	FROM agent_session_messages
	WHERE session_key = ?1
	ORDER BY id DESC
	LIMIT ?2
) sub
ORDER BY id ASC;

-- name: DeleteSessionMessagesBeforeID :exec
DELETE FROM agent_session_messages
WHERE session_key = ?1 AND id < ?2;

-- name: DeleteSessionMessagesByKey :exec
DELETE FROM agent_session_messages
WHERE session_key = ?;

-- name: DeleteSessionMessagesByPrefix :exec
DELETE FROM agent_session_messages
WHERE substr(session_key, 1, length(?1)) = ?1;
