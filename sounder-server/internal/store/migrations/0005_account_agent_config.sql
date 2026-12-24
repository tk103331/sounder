ALTER TABLE devices ADD COLUMN IF NOT EXISTS config_mode TEXT NOT NULL DEFAULT 'device';
ALTER TABLE devices ADD COLUMN IF NOT EXISTS default_model TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS account_agent_settings (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    models JSONB NOT NULL DEFAULT '{"providers":{}}'::jsonb,
    mcp JSONB NOT NULL DEFAULT '{"mcpServers":{}}'::jsonb,
    skills JSONB NOT NULL DEFAULT '[]'::jsonb,
    model TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
