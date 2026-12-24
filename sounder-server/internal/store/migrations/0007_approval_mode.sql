ALTER TABLE devices ADD COLUMN IF NOT EXISTS approval_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE account_agent_settings ADD COLUMN IF NOT EXISTS approval_mode TEXT NOT NULL DEFAULT 'standard';
