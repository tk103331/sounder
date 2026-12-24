ALTER TABLE devices ADD COLUMN IF NOT EXISTS inherit_models BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS inherit_mcp BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS inherit_skills BOOLEAN NOT NULL DEFAULT true;

UPDATE devices
SET inherit_models = (config_mode = 'shared'),
    inherit_mcp = (config_mode = 'shared'),
    inherit_skills = (config_mode = 'shared');
