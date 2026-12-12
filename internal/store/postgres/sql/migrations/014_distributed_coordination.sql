-- Add optional multi-node coordination tables for distributed budget leases and storm coalescing flights.
CREATE TABLE IF NOT EXISTS coordination_leases (
	scope TEXT NOT NULL,
	lease_key TEXT NOT NULL,
	holder_id TEXT NOT NULL,
	tier TEXT NOT NULL DEFAULT 'background',
	expires_at TIMESTAMPTZ NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (scope, lease_key)
);
CREATE INDEX IF NOT EXISTS idx_coordination_leases_scope_exp ON coordination_leases(scope, expires_at);

CREATE TABLE IF NOT EXISTS coordination_storm_flights (
	flight_id TEXT PRIMARY KEY,
	bucket_key TEXT NOT NULL,
	leader_json TEXT NOT NULL,
	sig_json TEXT NOT NULL,
	participants_json TEXT NOT NULL DEFAULT '[]',
	completed BOOLEAN NOT NULL DEFAULT FALSE,
	result_json TEXT NOT NULL DEFAULT '{}',
	reply TEXT NOT NULL DEFAULT '',
	error_text TEXT NOT NULL DEFAULT '',
	started_at TIMESTAMPTZ NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_coordination_storm_bucket ON coordination_storm_flights(bucket_key, completed, expires_at);
