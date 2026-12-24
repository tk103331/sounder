ALTER TABLE devices ADD COLUMN IF NOT EXISTS worker_type TEXT NOT NULL DEFAULT '';
UPDATE devices SET worker_type = CASE
    WHEN kind = 'cloud' THEN 'cloud-sandbox'
    ELSE 'personal-computer'
END
WHERE worker_type = '';

CREATE TABLE IF NOT EXISTS device_shares (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    recipient_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (device_id, recipient_id),
    CHECK (owner_id <> recipient_id)
);
CREATE INDEX IF NOT EXISTS device_shares_recipient_idx ON device_shares (recipient_id, created_at DESC);
