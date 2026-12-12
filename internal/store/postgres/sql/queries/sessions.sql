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
