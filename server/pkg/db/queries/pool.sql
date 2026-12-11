-- name: IsPoolRuntimeEligible :one
SELECT pool_runtime_eligible(
    sqlc.arg(agent_id)::uuid,
    sqlc.arg(runtime_id)::uuid,
    sqlc.narg(originator_user_id)::uuid
)::boolean AS eligible;

-- name: ListPoolCandidateRuntimes :many
-- Eligible runtimes for a pooled agent (eligibility lives in
-- pool_runtime_eligible) plus per-MACHINE load. Load is counted across every
-- runtime sharing the daemon_id, in every workspace, because one machine's
-- capacity is shared by all of them.
SELECT
    r.id AS runtime_id,
    r.owner_id,
    r.daemon_id,
    r.pool_role,
    (r.status = 'online')::boolean AS online,
    r.last_seen_at,
    (
        SELECT count(*) FROM agent_task_queue t
        JOIN agent_runtime mr ON mr.id = t.runtime_id
        WHERE mr.daemon_id = r.daemon_id
          AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
    )::int AS machine_active,
    (
        SELECT count(*) FROM agent_task_queue t
        JOIN agent_runtime mr ON mr.id = t.runtime_id
        WHERE mr.daemon_id = r.daemon_id
          AND t.status = 'queued'
    )::int AS machine_queued,
    COALESCE(r.daemon_max_concurrent_tasks, 20)::int AS machine_capacity
FROM agent_runtime r
WHERE pool_runtime_eligible(sqlc.arg(agent_id)::uuid, r.id, sqlc.narg(originator_user_id)::uuid)
ORDER BY r.id;

-- name: GetAgentHomeRuntime :one
-- The runtime this agent last ran in the given scope (issue, chat session or
-- doc). For chat, falls back to chat_session.runtime_id when no task has been
-- dispatched yet.
SELECT x.runtime_id::uuid AS runtime_id
FROM (
    SELECT t.runtime_id, t.first_dispatched_at AS ts
    FROM agent_task_queue t
    WHERE t.agent_id = sqlc.arg(agent_id)::uuid
      AND t.first_dispatched_at IS NOT NULL
      AND t.runtime_id IS NOT NULL
      AND (
          (sqlc.narg(issue_id)::uuid IS NOT NULL AND t.issue_id = sqlc.narg(issue_id)::uuid)
          OR (sqlc.narg(chat_session_id)::uuid IS NOT NULL AND t.chat_session_id = sqlc.narg(chat_session_id)::uuid)
          OR (sqlc.narg(doc_id)::uuid IS NOT NULL AND t.doc_id = sqlc.narg(doc_id)::uuid)
      )
    UNION ALL
    SELECT cs.runtime_id, '-infinity'::timestamptz AS ts
    FROM chat_session cs
    WHERE sqlc.narg(chat_session_id)::uuid IS NOT NULL
      AND cs.id = sqlc.narg(chat_session_id)::uuid
      AND cs.runtime_id IS NOT NULL
) x
ORDER BY x.ts DESC
LIMIT 1;

-- name: GetIssueLatestDaemonID :one
-- The machine that most recently ran any task on this issue.
SELECT r.daemon_id::text AS daemon_id
FROM agent_task_queue t
JOIN agent_runtime r ON r.id = t.runtime_id
WHERE t.issue_id = $1
  AND t.first_dispatched_at IS NOT NULL
  AND r.daemon_id IS NOT NULL
ORDER BY t.first_dispatched_at DESC
LIMIT 1;

-- name: ListIssueProjectLocalDirectoryDaemonIDs :many
-- Daemons that hold a local_directory resource of the issue's project. Empty
-- when the issue has no project or the project has no local directory.
SELECT DISTINCT (pr.resource_ref->>'daemon_id')::text AS daemon_id
FROM issue i
JOIN project_resource pr ON pr.project_id = i.project_id AND pr.workspace_id = i.workspace_id
WHERE i.id = $1
  AND pr.resource_type = 'local_directory'
  AND COALESCE(pr.resource_ref->>'daemon_id', '') <> '';

-- name: SetTaskPlacement :exec
UPDATE agent_task_queue SET placement = sqlc.arg(placement)::jsonb WHERE id = sqlc.arg(id);

-- name: CountAgentActiveTasksOnMachine :one
-- A pooled agent's capacity-bearing tasks on the claiming runtime's machine:
-- every runtime sharing its daemon_id (in any workspace), plus the runtime
-- itself. Same status set as CountRunningTasks. A pooled agent's
-- max_concurrent_tasks caps it per machine, not across the pool.
SELECT count(*) FROM agent_task_queue t
JOIN agent_runtime mr ON mr.id = t.runtime_id
WHERE t.agent_id = sqlc.arg(agent_id)::uuid
  AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
  AND (
      mr.id = sqlc.arg(runtime_id)::uuid
      OR mr.daemon_id = (SELECT r.daemon_id FROM agent_runtime r WHERE r.id = sqlc.arg(runtime_id)::uuid)
  );
