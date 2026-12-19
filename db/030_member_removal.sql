-- Removing a workspace member disables the account instead of deleting it,
-- so their pipelines, connections and audit history stay where they are.
-- A disabled user cannot sign in, refresh a session or use their API tokens.
ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled_at TIMESTAMPTZ;
