-- Whether a machine's runtime contributes to the pool: 'none' (default),
-- 'team' (any member's pooled run) or 'personal' (only runs originated by the
-- runtime owner). daemon_max_concurrent_tasks is the machine-wide cap the
-- daemon reports; NULL means no cap.
ALTER TABLE agent_runtime
    ADD COLUMN IF NOT EXISTS pool_role TEXT NOT NULL DEFAULT 'none',
    ADD COLUMN IF NOT EXISTS daemon_max_concurrent_tasks INTEGER;
