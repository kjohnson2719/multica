CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_pooled_queued ON agent_task_queue (runtime_id) WHERE status = 'queued' AND placement IS NOT NULL;
