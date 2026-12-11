-- Records where a pooled task was placed (nullable; NULL for bound tasks).
ALTER TABLE agent_task_queue ADD COLUMN IF NOT EXISTS placement JSONB;
