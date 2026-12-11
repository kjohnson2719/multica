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
-- capacity is shared by all of them. agent_machine_active and runtime_active
-- feed the same caps the claim path enforces (CountAgentActiveTasksOnMachine
-- against the agent's max_concurrent_tasks, and the runtime's own
-- max_concurrent_tasks; runtime_capacity 0 means none), so placement can tell
-- a machine that is full for this agent. The workspace + pool_role prefilter
-- (idx_agent_runtime_pool) keeps pool_runtime_eligible off every other
-- runtime in the database.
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
    COALESCE(r.daemon_max_concurrent_tasks, 20)::int AS machine_capacity,
    (
        SELECT count(*) FROM agent_task_queue t
        JOIN agent_runtime mr ON mr.id = t.runtime_id
        WHERE t.agent_id = sqlc.arg(agent_id)::uuid
          AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
          AND (mr.id = r.id OR mr.daemon_id = r.daemon_id)
    )::int AS agent_machine_active,
    (
        SELECT count(*) FROM agent_task_queue t
        WHERE t.runtime_id = r.id
          AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
    )::int AS runtime_active,
    COALESCE(r.max_concurrent_tasks, 0)::int AS runtime_capacity
FROM agent_runtime r
WHERE r.workspace_id = (SELECT a.workspace_id FROM agent a WHERE a.id = sqlc.arg(agent_id)::uuid)
  AND r.pool_role <> 'none'
  AND pool_runtime_eligible(sqlc.arg(agent_id)::uuid, r.id, sqlc.narg(originator_user_id)::uuid)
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

-- name: ListPooledQueuedTasksForRebalance :many
-- Queued and deferred tasks of pooled agents that the rebalancer may need to
-- move, with the facts rebalanceAction decides on. Joins through
-- agent.placement_mode so a task queued before its agent switched to pooled
-- (placement IS NULL) is included; such a task reads as rule 'team' placed at
-- created_at with no pool originator. Eligibility is judged against the
-- task's own pool originator. A deferred task keeps its status when it moves.
--
-- The WHERE clause is a coarse prefilter that mirrors rebalanceAction (Go is
-- authoritative), so the row limit is spent on tasks that may need action:
--   * ineligible on its runtime (moved, or, once it has had nowhere to go for
--     10 minutes, failed);
--   * offline past the grace for its rule, with some eligible runtime online
--     on another machine (otherwise re-placement could only park it again);
--   * a queued team placement (or an issue-machine placement on a team
--     runtime) that waited past busy_before on a machine that is full for its
--     agent while another eligible team machine is not;
--   * eligible again while still carrying a stranded marker (cleared).
-- "Full for the agent" is the claim path's set of caps: the machine's active
-- tasks at its capacity, the agent's active tasks on the machine at its
-- max_concurrent_tasks, or the runtime's own max_concurrent_tasks reached.
-- The probes for other machines sit behind CASE so they run only for rows
-- that already qualify on their own facts. Every CTE is MATERIALIZED so each
-- probe runs once per row even though the flags are both selected and
-- filtered on (an inlined CTE would evaluate them twice).
--
-- Rows come in task-id order after after_task_id (a keyset cursor the service
-- advances each round and resets at the end), so a task that qualifies but
-- still cannot be placed (e.g. a local-directory restriction) cannot keep
-- movable tasks out of the row limit round after round.
WITH cand AS MATERIALIZED (
    SELECT
        atq.id AS task_id,
        atq.agent_id,
        atq.runtime_id,
        atq.issue_id,
        atq.chat_session_id,
        atq.doc_id,
        atq.placement,
        atq.created_at,
        atq.status,
        a.workspace_id,
        a.max_concurrent_tasks AS agent_capacity,
        r.daemon_id,
        r.pool_role AS runtime_pool_role,
        r.max_concurrent_tasks AS runtime_capacity,
        COALESCE(NULLIF(atq.placement->>'rule', ''), 'team') AS rule,
        COALESCE((atq.placement->>'placed_at')::timestamptz, atq.created_at) AS queued_since,
        NULLIF(atq.placement->>'pool_originator', '')::uuid AS pool_originator,
        COALESCE(atq.placement ? 'stranded_at', false) AS stranded,
        (r.status = 'online') AS runtime_online,
        COALESCE(r.last_seen_at, '-infinity'::timestamptz) AS runtime_last_seen,
        COALESCE(r.daemon_max_concurrent_tasks, 20) AS machine_capacity
    FROM agent a
    JOIN agent_task_queue atq ON atq.agent_id = a.id AND atq.status IN ('queued', 'deferred')
    JOIN agent_runtime r ON r.id = atq.runtime_id
    WHERE a.placement_mode = 'pooled'
      AND (sqlc.narg(workspace_id)::uuid IS NULL OR a.workspace_id = sqlc.narg(workspace_id)::uuid)
),
-- Active tasks per machine, counted once per daemon_id (not once per
-- candidate row): a machine's capacity is shared by every runtime on it, in
-- every workspace.
machine_load AS MATERIALIZED (
    SELECT mr.daemon_id, count(*) AS active
    FROM agent_runtime mr
    JOIN agent_task_queue t ON t.runtime_id = mr.id
    WHERE mr.daemon_id IN (SELECT DISTINCT c.daemon_id FROM cand c WHERE c.daemon_id IS NOT NULL)
      AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
    GROUP BY mr.daemon_id
),
scored AS MATERIALIZED (
    SELECT
        c.*,
        pool_runtime_eligible(c.agent_id, c.runtime_id, c.pool_originator) AS still_eligible,
        COALESCE(ml.active, 0) AS machine_active
    FROM cand c
    LEFT JOIN machine_load ml ON ml.daemon_id = c.daemon_id
),
busy AS MATERIALIZED (
    SELECT
        s.*,
        CASE
            WHEN s.still_eligible
                 AND s.status = 'queued'
                 AND s.runtime_online
                 AND (s.rule = 'team' OR (s.rule = 'issue_machine' AND s.runtime_pool_role = 'team'))
                 AND s.queued_since <= sqlc.arg(busy_before)::timestamptz
            THEN s.machine_active >= s.machine_capacity
                 OR (
                     SELECT count(*) FROM agent_task_queue t
                     JOIN agent_runtime mr ON mr.id = t.runtime_id
                     WHERE t.agent_id = s.agent_id
                       AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
                       AND (mr.id = s.runtime_id OR mr.daemon_id = s.daemon_id)
                 ) >= s.agent_capacity
                 OR (
                     s.runtime_capacity IS NOT NULL
                     AND (
                         SELECT count(*) FROM agent_task_queue t
                         WHERE t.runtime_id = s.runtime_id
                           AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
                     ) >= s.runtime_capacity
                 )
            ELSE false
        END AS full_for_agent
    FROM scored s
),
flagged AS MATERIALIZED (
    SELECT
        b.*,
        CASE
            WHEN b.still_eligible
                 AND NOT b.runtime_online
                 AND b.runtime_last_seen <= CASE WHEN b.rule = 'home_runtime'
                                                 THEN sqlc.arg(home_offline_before)::timestamptz
                                                 ELSE sqlc.arg(offline_before)::timestamptz END
            THEN EXISTS (
                SELECT 1 FROM agent_runtime o
                WHERE o.workspace_id = b.workspace_id
                  AND o.pool_role <> 'none'
                  AND o.status = 'online'
                  AND o.daemon_id IS DISTINCT FROM b.daemon_id
                  AND pool_runtime_eligible(b.agent_id, o.id, b.pool_originator)
            )
            ELSE false
        END AS offline_movable,
        CASE
            WHEN b.full_for_agent
            THEN EXISTS (
                SELECT 1 FROM agent_runtime o
                WHERE o.workspace_id = b.workspace_id
                  AND o.pool_role = 'team'
                  AND o.status = 'online'
                  AND o.daemon_id IS DISTINCT FROM b.daemon_id
                  AND pool_runtime_eligible(b.agent_id, o.id, b.pool_originator)
                  AND (
                      SELECT count(*) FROM agent_task_queue t
                      JOIN agent_runtime mr ON mr.id = t.runtime_id
                      WHERE mr.daemon_id = o.daemon_id
                        AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
                  ) < COALESCE(o.daemon_max_concurrent_tasks, 20)
                  AND (
                      SELECT count(*) FROM agent_task_queue t
                      JOIN agent_runtime mr ON mr.id = t.runtime_id
                      WHERE t.agent_id = b.agent_id
                        AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
                        AND (mr.id = o.id OR mr.daemon_id = o.daemon_id)
                  ) < b.agent_capacity
                  AND (
                      o.max_concurrent_tasks IS NULL
                      OR (
                          SELECT count(*) FROM agent_task_queue t
                          WHERE t.runtime_id = o.id
                            AND t.status IN ('dispatched', 'running', 'waiting_local_directory')
                      ) < o.max_concurrent_tasks
                  )
            )
            ELSE false
        END AS free_team_capacity_elsewhere
    FROM busy b
)
SELECT
    f.task_id::uuid AS task_id,
    f.agent_id::uuid AS agent_id,
    f.runtime_id::uuid AS runtime_id,
    f.issue_id::uuid AS issue_id,
    f.chat_session_id::uuid AS chat_session_id,
    f.doc_id::uuid AS doc_id,
    f.placement::jsonb AS placement,
    f.created_at::timestamptz AS created_at,
    f.status::text AS status,
    COALESCE(f.daemon_id, '')::text AS daemon_id,
    f.runtime_pool_role::text AS runtime_pool_role,
    f.runtime_online::boolean AS runtime_online,
    f.runtime_last_seen::timestamptz AS runtime_last_seen,
    f.still_eligible::boolean AS still_eligible,
    f.machine_active::int AS machine_active,
    f.machine_capacity::int AS machine_capacity,
    f.full_for_agent::boolean AS full_for_agent,
    f.free_team_capacity_elsewhere::boolean AS free_team_capacity_elsewhere
FROM flagged f
WHERE (NOT f.still_eligible OR f.offline_movable OR f.free_team_capacity_elsewhere OR (f.still_eligible AND f.stranded))
  AND (sqlc.narg(after_task_id)::uuid IS NULL OR f.task_id > sqlc.narg(after_task_id)::uuid)
ORDER BY f.task_id
LIMIT sqlc.arg(row_limit);

-- name: MarkPooledTaskStranded :execrows
-- Records when the rebalancer first found an ineligible pooled task with
-- nowhere to go (placement.stranded_at), unless already recorded. Fenced on
-- the task still being pending on the same runtime.
UPDATE agent_task_queue
SET placement = COALESCE(placement, '{}'::jsonb)
    || jsonb_build_object('stranded_at', sqlc.arg(stranded_at)::timestamptz)
WHERE id = sqlc.arg(id)::uuid
  AND runtime_id = sqlc.arg(runtime_id)::uuid
  AND status IN ('queued', 'deferred')
  AND NOT COALESCE(placement ? 'stranded_at', false);

-- name: ClearPooledTaskStranded :execrows
-- Drops the stranded marker from a pooled task that is eligible again.
UPDATE agent_task_queue
SET placement = placement - 'stranded_at'
WHERE id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'deferred')
  AND placement ? 'stranded_at';

-- name: FailStrandedPooledTask :many
-- Fails a pending pooled task that has had no machine able to run it since
-- stranded_before (agent_pool_no_machine). Re-checks, under the row lock, that
-- it is still pending on the same runtime and still ineligible there, so a
-- claim, a move or a machine joining the pool wins. :many so the caller can
-- settle it through terminateTasksInTx.
UPDATE agent_task_queue t
SET status = 'failed',
    completed_at = now(),
    error = sqlc.arg(error)::text,
    failure_reason = 'agent_pool_no_machine',
    wait_reason = NULL,
    prepare_lease_expires_at = NULL
WHERE t.id = sqlc.arg(id)::uuid
  AND t.runtime_id = sqlc.arg(runtime_id)::uuid
  AND t.status IN ('queued', 'deferred')
  AND (t.placement->>'stranded_at')::timestamptz <= sqlc.arg(stranded_before)::timestamptz
  AND NOT pool_runtime_eligible(t.agent_id, t.runtime_id, NULLIF(t.placement->>'pool_originator', '')::uuid)
RETURNING t.*;

-- name: ListPooledQueuedTasksOnRuntimes :many
-- Queued and deferred tasks of pooled agents stamped on any of the given
-- runtimes, for RelocatePooledQueuedTasks (a deferred task keeps its status
-- when it moves). Includes tasks with no placement (queued before the agent
-- switched to pooled). only_ineligible keeps just the tasks their
-- runtime can no longer run for their own pool originator (a pool-role
-- narrowing must not evict the runs a personal machine still accepts).
SELECT
    atq.id AS task_id,
    atq.agent_id,
    atq.runtime_id,
    atq.issue_id,
    atq.chat_session_id,
    atq.doc_id,
    atq.placement,
    atq.created_at
FROM agent_task_queue atq
JOIN agent a ON a.id = atq.agent_id
WHERE atq.runtime_id = ANY(sqlc.arg(runtime_ids)::uuid[])
  AND atq.status IN ('queued', 'deferred')
  AND a.placement_mode = 'pooled'
  AND (
      NOT sqlc.arg(only_ineligible)::boolean
      OR NOT pool_runtime_eligible(atq.agent_id, atq.runtime_id, NULLIF(atq.placement->>'pool_originator', '')::uuid)
  )
ORDER BY atq.priority DESC, atq.created_at, atq.id;

-- name: StampPooledSwitchTaskPlacements :execrows
-- Bound -> pooled switch: stamps a placement on the agent's pending tasks
-- that have none (queued while the agent was bound), so they are judged like
-- any pooled run: rule team, placed now. pool_originator is the stored
-- originator only when the stored attribution shows that human's own direct
-- action. HumanAction itself is not stored, so it is read from
-- originator_source = 'direct_human' with an evidence kind other than
-- issue_assignment: that kind is shared by an actor's assignment (a direct
-- action) and the issue-creator fallback (not one), so it stays team-only.
-- Every other direct_human row (a member comment, chat, quick-create, rerun,
-- manual autopilot run, app decision) is the human's own action. Runs in the
-- switch transaction after the agent row is locked (agent, then task rows).
UPDATE agent_task_queue
SET placement = jsonb_build_object('rule', 'team', 'placed_at', now())
    || CASE
           WHEN originator_source = 'direct_human'
                AND originator_user_id IS NOT NULL
                AND trigger_evidence_kind IS DISTINCT FROM 'issue_assignment'
           THEN jsonb_build_object('pool_originator', originator_user_id::text)
           ELSE '{}'::jsonb
       END
WHERE agent_id = sqlc.arg(agent_id)::uuid
  AND status IN ('queued', 'deferred')
  AND placement IS NULL;

-- name: ListRuntimeDaemonIDs :many
-- The machines behind the given runtimes.
SELECT DISTINCT r.daemon_id::text AS daemon_id
FROM agent_runtime r
WHERE r.id = ANY(sqlc.arg(runtime_ids)::uuid[])
  AND r.daemon_id IS NOT NULL;

-- name: MovePooledQueuedTask :execrows
-- Compare-and-set move of a queued or deferred pooled task to a new runtime;
-- the status is left as it is. Zero rows means a claim (or another move)
-- won. The caller holds the agent lock (LockAgentForTaskEnqueue) first, so
-- the order is agent, then this row. Fenced against workspace teardown like
-- every task ownership write (lock_task_owner_rows, migration 284).
UPDATE agent_task_queue
SET runtime_id = sqlc.arg(new_runtime_id)::uuid,
    placement = sqlc.arg(placement)::jsonb
WHERE id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'deferred')
  AND runtime_id = sqlc.arg(old_runtime_id)::uuid
  AND lock_task_owner_rows(agent_id, NULL, sqlc.arg(new_runtime_id)::uuid);

-- name: UpdateAgentRuntimePoolRoleForMachine :many
-- Sets pool_role on every local runtime of one machine (workspace + daemon_id)
-- that owner_id owns, returning each row's previous role so the caller can
-- relocate queued pooled tasks off runtimes whose role narrowed. Only
-- agent_runtime rows are locked (FOR NO KEY UPDATE, id order), never agent
-- rows, so this cannot invert the agent -> runtime lock order (MUL-9501).
-- Registration upserts never write pool_role, so a daemon restart keeps it.
WITH prev AS (
    SELECT id, pool_role
    FROM agent_runtime
    WHERE workspace_id = sqlc.arg(workspace_id)::uuid
      AND daemon_id = sqlc.arg(daemon_id)::text
      AND owner_id = sqlc.arg(owner_id)::uuid
      AND runtime_mode = 'local'
    ORDER BY id
    FOR NO KEY UPDATE
)
UPDATE agent_runtime r
SET pool_role = sqlc.arg(pool_role)::text, updated_at = now()
FROM prev
WHERE r.id = prev.id
RETURNING r.id, prev.pool_role AS previous_pool_role;

-- name: InheritMachinePoolRole :one
-- A runtime row just inserted for a new tool on a machine joins the pool the
-- way the owner's other runtimes on that machine already do (the role is set
-- per machine). Reads the most recently updated sibling with a role (same
-- workspace, daemon_id and owner); only a row still at 'none' is written, so
-- an existing row's role is never overwritten. No row when nothing applies.
UPDATE agent_runtime r
SET pool_role = s.pool_role, updated_at = now()
FROM (
    SELECT sib.pool_role
    FROM agent_runtime sib
    WHERE sib.workspace_id = sqlc.arg(workspace_id)::uuid
      AND sib.daemon_id = sqlc.arg(daemon_id)::text
      AND sib.owner_id = sqlc.arg(owner_id)::uuid
      AND sib.id <> sqlc.arg(id)::uuid
      AND sib.runtime_mode = 'local'
      AND sib.pool_role <> 'none'
    ORDER BY sib.updated_at DESC, sib.id
    LIMIT 1
) s
WHERE r.id = sqlc.arg(id)::uuid
  AND r.pool_role = 'none'
RETURNING r.pool_role;

-- name: CarryRuntimePoolRole :exec
-- Legacy runtime merge: the surviving row takes the merged row's pool role
-- when it has none of its own. Both rows are already locked by the merge.
UPDATE agent_runtime n
SET pool_role = o.pool_role, updated_at = now()
FROM agent_runtime o
WHERE n.id = sqlc.arg(new_id)::uuid
  AND o.id = sqlc.arg(old_id)::uuid
  AND n.pool_role = 'none'
  AND o.pool_role <> 'none';

-- name: SetDaemonMaxConcurrentTasks :exec
-- Records the machine-wide task limit a daemon reported at registration on
-- every runtime row of that daemon in the workspace. Placement and the
-- rebalancer read it as the machine's capacity (NULL means the default).
UPDATE agent_runtime
SET daemon_max_concurrent_tasks = sqlc.arg(value)::int
WHERE workspace_id = sqlc.arg(workspace_id)::uuid
  AND daemon_id = sqlc.arg(daemon_id)::text
  AND daemon_max_concurrent_tasks IS DISTINCT FROM sqlc.arg(value)::int;

-- name: CountPoolMachinesOnlineForAgents :many
-- Per pooled agent, the distinct machines (daemon_id) with an online runtime
-- that may run the agent's runs for viewer_id as pool originator: team
-- machines plus the viewer's own personal machines. A NULL viewer counts team
-- machines only.
SELECT a.id AS agent_id, count(DISTINCT r.daemon_id)::int AS machines_online
FROM agent a
JOIN agent_runtime r ON r.workspace_id = a.workspace_id
WHERE a.id = ANY(sqlc.arg(agent_ids)::uuid[])
  AND a.placement_mode = 'pooled'
  AND r.status = 'online'
  AND r.pool_role <> 'none'
  AND pool_runtime_eligible(a.id, r.id, sqlc.narg(viewer_id)::uuid)
GROUP BY a.id;
