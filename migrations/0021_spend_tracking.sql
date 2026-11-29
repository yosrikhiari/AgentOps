-- Spend tracking: price per 1k tokens per model, and per-key spend in USD.
CREATE TABLE IF NOT EXISTS model_prices (
  model TEXT PRIMARY KEY,
  price_per_1k_input  DOUBLE PRECISION NOT NULL DEFAULT 0,
  price_per_1k_output DOUBLE PRECISION NOT NULL DEFAULT 0,
  currency TEXT NOT NULL DEFAULT 'USD'
);
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS spend_usd DOUBLE PRECISION NOT NULL DEFAULT 0;

-- Seed default prices (Ollama = $0, cloud = provider rate).
INSERT INTO model_prices (model, price_per_1k_input, price_per_1k_output, currency) VALUES
  ('qwen2.5:3b-instruct', 0, 0, 'USD'),
  ('qwen2.5:7b-instruct-q4_K_M', 0, 0, 'USD'),
  ('openai/gpt-oss-20b', 0.0001, 0.0002, 'USD'),
  ('llama-3.1-8b-instant', 0.00005, 0.00008, 'USD')
ON CONFLICT (model) DO NOTHING;
