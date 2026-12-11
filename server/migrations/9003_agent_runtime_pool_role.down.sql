ALTER TABLE agent_runtime
    DROP COLUMN IF EXISTS daemon_max_concurrent_tasks,
    DROP COLUMN IF EXISTS pool_role;
