-- Add additive instructions_hash column on agent_sessions for prompt hot-invalidation.
ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS instructions_hash TEXT NOT NULL DEFAULT '';
