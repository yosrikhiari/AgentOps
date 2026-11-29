-- Opt-in capture: prompts/answers encrypted at rest (AES-256-GCM).
-- Only captured when the key has capture_enabled = true.
--
-- One ciphertext, one nonce per row: prompt and answer are serialised into a
-- single JSON payload before encryption. Storing them as two ciphertexts under
-- one shared nonce would reuse the GCM nonce with the same key, which is a
-- catastrophic break (keystream reuse); a single seal keeps exactly one nonce
-- per (key, plaintext).
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS capture_enabled BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS capture_retention_days INT NOT NULL DEFAULT 30;

CREATE TABLE IF NOT EXISTS captured_prompts (
  id         SERIAL PRIMARY KEY,
  key_id     INT NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
  trace_id   TEXT NOT NULL DEFAULT '',
  model      TEXT NOT NULL DEFAULT '',
  payload    BYTEA NOT NULL,
  nonce      BYTEA NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS captured_prompts_key_idx ON captured_prompts (key_id, created_at DESC);
CREATE INDEX IF NOT EXISTS captured_prompts_expires_idx ON captured_prompts (expires_at);
