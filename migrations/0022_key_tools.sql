-- Per-key MCP tool allow-list. Empty = all tools allowed.
CREATE TABLE IF NOT EXISTS api_key_tools (
  key_id   INT NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
  tool     TEXT NOT NULL,
  PRIMARY KEY (key_id, tool)
);
