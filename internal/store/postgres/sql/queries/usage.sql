-- name: InsertUsageLog :exec
INSERT INTO usage_logs (
	request_id, actor, agent_name, executor, model,
	prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens,
	cost_usd, created_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12);

-- name: AggregateMonthlyUsageByAgent :many
SELECT agent_name,
       COUNT(*)::bigint AS calls,
       COALESCE(SUM(prompt_tokens), 0)::bigint AS prompt_tokens,
       COALESCE(SUM(completion_tokens), 0)::bigint AS completion_tokens,
       COALESCE(SUM(cache_read_tokens), 0)::bigint AS cache_read_tokens,
       COALESCE(SUM(cache_creation_tokens), 0)::bigint AS cache_creation_tokens,
       COALESCE(SUM(total_tokens), 0)::bigint AS total_tokens,
       COALESCE(SUM(cost_usd), 0)::double precision AS cost_usd
FROM usage_logs
WHERE created_at >= sqlc.arg(start_time)::text
  AND created_at < sqlc.arg(end_time)::text
GROUP BY agent_name
ORDER BY SUM(cost_usd) DESC, SUM(total_tokens) DESC, agent_name ASC;
