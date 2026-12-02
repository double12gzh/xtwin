ALTER TABLE audit_logs
	ADD COLUMN IF NOT EXISTS request_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_audit_logs_request_id
	ON audit_logs(request_id);

CREATE INDEX IF NOT EXISTS idx_usage_logs_request_id
	ON usage_logs(request_id);

CREATE INDEX IF NOT EXISTS idx_kb_telemetry_request_id
	ON kb_telemetry(request_id);
