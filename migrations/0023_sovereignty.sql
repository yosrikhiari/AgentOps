-- Sovereignty policy: per-key data_policy and blocked request audit.
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS data_policy TEXT NOT NULL DEFAULT 'cloud_ok';
CREATE TABLE IF NOT EXISTS sovereignty_audit (
  id         SERIAL PRIMARY KEY,
  key_id     INT REFERENCES api_keys(id) ON DELETE CASCADE,
  reason     TEXT NOT NULL,
  pii_types  TEXT[] NOT NULL DEFAULT '{}',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sovereignty_audit_key_idx ON sovereignty_audit (key_id, created_at DESC);