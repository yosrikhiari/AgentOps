-- Shadow-test auto-promotion: sample quality-tier traffic, run the fast model in
-- the background, grade both answers with the same rubric, and record the
-- evidence per task type. No prompt or answer text is stored (same rule as spans:
-- prompts never reach spans/shadow rows). Promotion is a read-time decision:
-- n >= 100 and Welch p < 0.05 and fast mean >= quality mean - margin.

CREATE TABLE IF NOT EXISTS shadow_results (
  id            BIGSERIAL PRIMARY KEY,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  trace_id      TEXT NOT NULL DEFAULT '',
  task_type     TEXT NOT NULL DEFAULT 'unknown',
  quality_model TEXT NOT NULL DEFAULT '',
  fast_model    TEXT NOT NULL DEFAULT '',
  quality_score INT  NOT NULL DEFAULT 0,  -- rubric 1-5, 0 = not graded
  fast_score    INT  NOT NULL DEFAULT 0,
  quality_ms    INT  NOT NULL DEFAULT 0,
  fast_ms       INT  NOT NULL DEFAULT 0,
  quality_tokens INT NOT NULL DEFAULT 0,
  fast_tokens   INT  NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS shadow_results_task_type_idx ON shadow_results (task_type, created_at DESC);
CREATE INDEX IF NOT EXISTS shadow_results_created_idx   ON shadow_results (created_at DESC);
