CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runtime_pool ON agent_runtime (workspace_id, pool_role) WHERE pool_role <> 'none';
