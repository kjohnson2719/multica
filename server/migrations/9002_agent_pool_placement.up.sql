-- Pooled agents: an agent with placement_mode = 'pooled' has no bound runtime;
-- each run is placed on any eligible machine. pool_provider names the tool
-- (built-in provider) the run needs; pool_runtime_profile_id names a custom
-- runtime profile instead. Plain columns, no foreign keys (house rule).
-- Constant defaults keep the ALTER catalog-only.
ALTER TABLE agent
    ADD COLUMN IF NOT EXISTS placement_mode TEXT NOT NULL DEFAULT 'bound',
    ADD COLUMN IF NOT EXISTS pool_provider TEXT,
    ADD COLUMN IF NOT EXISTS pool_runtime_profile_id UUID;
