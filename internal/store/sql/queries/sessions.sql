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
