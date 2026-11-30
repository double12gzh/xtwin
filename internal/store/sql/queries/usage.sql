-- name: InsertUsageLog :exec
INSERT INTO usage_logs (
	request_id, actor, agent_name, executor, model,
	prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens,
	cost_usd, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: AggregateMonthlyUsageByAgent :many
SELECT agent_name,
       CAST(COUNT(*) AS INTEGER) AS calls,
       CAST(COALESCE(SUM(prompt_tokens), 0) AS INTEGER) AS prompt_tokens,
       CAST(COALESCE(SUM(completion_tokens), 0) AS INTEGER) AS completion_tokens,
       CAST(COALESCE(SUM(cache_read_tokens), 0) AS INTEGER) AS cache_read_tokens,
       CAST(COALESCE(SUM(cache_creation_tokens), 0) AS INTEGER) AS cache_creation_tokens,
       CAST(COALESCE(SUM(total_tokens), 0) AS INTEGER) AS total_tokens,
       CAST(COALESCE(SUM(cost_usd), 0) AS REAL) AS cost_usd
FROM usage_logs
WHERE created_at >= CAST(sqlc.arg(start_time) AS TEXT)
  AND created_at < CAST(sqlc.arg(end_time) AS TEXT)
GROUP BY agent_name
ORDER BY SUM(cost_usd) DESC, SUM(total_tokens) DESC, agent_name ASC;
