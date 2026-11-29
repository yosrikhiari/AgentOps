-- Monthly spend budgets per key. A budget of 0 means unlimited (the default,
-- so existing keys keep working unchanged).
--
-- spend_month holds the calendar month ("YYYY-MM") that spend_month_usd counts
-- towards. AddSpend rolls the counter over when the month changes, so the
-- enforcement check is a single comparison and never needs a background job.
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS monthly_budget_usd DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS spend_month_usd DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS spend_month TEXT NOT NULL DEFAULT '';
