ALTER TABLE devices ADD COLUMN IF NOT EXISTS inherit_access BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS access_policy JSONB NOT NULL DEFAULT '{"desktop":false,"web":false,"mobile":false}'::jsonb;

ALTER TABLE account_agent_settings ADD COLUMN IF NOT EXISTS device_access JSONB NOT NULL DEFAULT '{"sandbox":{"desktop":true,"web":true,"mobile":true},"personalComputer":{"desktop":true,"web":false,"mobile":false}}'::jsonb;

-- Preserve existing personal-computer sharing choices when switching to channel policies.
UPDATE devices
SET inherit_access = FALSE,
    access_policy = jsonb_build_object('desktop', TRUE, 'web', remote_access, 'mobile', remote_access)
WHERE worker_type = 'personal-computer' AND remote_access = TRUE;
