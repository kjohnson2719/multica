# Pooled Agents Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let an agent be defined once with no bound runtime and have each of its runs placed, at enqueue time, on an eligible team server or the originator's personal machine, with returning agents sent back to their home runtime and stranded queued runs moved by a rebalancer.

**Architecture:** A new placement step (`server/internal/service/placement.go`) picks a concrete runtime before every task insert and stamps it exactly as today, so the per-runtime claim machinery is untouched. One SQL function, `pool_runtime_eligible`, is the single source of truth for "may this pooled agent's task run on this runtime", used by placement, the claim fences, and the rebalancer. A periodic rebalancer re-places queued pooled tasks with a compare-and-set update.

**Tech Stack:** Go (chi, pgx/v5, sqlc v1.31.1), PostgreSQL, TypeScript (Zod, TanStack Query, React), vitest.

**Spec:** `docs/superpowers/specs/2026-12-11-agent-runtime-pools-design.md` (read it before any task).

## Global Constraints

- Work on a branch, never `main`: `git checkout -b feat/agent-pools`.
- Bound agents (`placement_mode = 'bound'`) keep every existing behavior and check. Every change below is gated on `placement_mode = 'pooled'`.
- Migrations: no foreign keys or cascades. `CREATE INDEX CONCURRENTLY IF NOT EXISTS` only in single-statement files, each registered in `concurrentIndexCleanups` in `server/cmd/migrate/main.go`. Idempotent DDL (`IF [NOT] EXISTS`). Run `node scripts/check-migration-numbers.mjs --head HEAD` against upstream `main` before any merge, and renumber on collision.
- Run `make sqlc` after every `.sql` query change and commit the generated files.
- Row lock order (MUL-9501): never lock `agent_runtime` before `agent` except with `FOR NO KEY UPDATE`. Placement reads runtimes with plain `SELECT` (no row locks). The rebalancer locks only `agent_task_queue` rows.
- Feature flag `agent_pools_v1` (server `AgentPoolsV1`, frontend `AGENT_POOLS_V1_FLAG`), default off, gates **only** the API and UI that switch an agent to pooled or set a pool role. Already-pooled agents keep running when it is off.
- Do not document the feature in `apps/docs/content/docs/` or `README*.md` while the flag is default-off (AGENTS.md, PR #11111). Say so in the PR description.
- Frontend: parse every new response field through lenient Zod with `.catch()` defaults: `placement_mode` → `"bound"`, `pool_role` → `"none"`. UI strings go in all 9 locales (en, es, fr, ja, ko, pt-BR, ru, zh-Hans, zh-Hant).
- Placement values copied from the spec: home-runtime offline grace **10 minutes**; personal/team offline grace **60 seconds**; team busy wait **60 seconds**; rebalancer interval **20 seconds**; default machine capacity **20** when the daemon has not reported one.
- Only runtimes with a non-null `daemon_id` and `runtime_mode = 'local'` can have a pool role. Cloud runtimes (e.g. Qoder) cannot.
- Public repo writing rules (AGENTS.md): English-only comments, no internal hosts or business details.

## Review Focus

1. **A teammate triggers a pooled agent while the owner has a personal machine online.** The task must never land on, be parked on, or be moved to that personal machine. *Test: Task 2 `TestChoosePlacementNeverUsesOtherUsersPersonalMachine`, Task 5 `TestRebalanceNeverMovesToOtherUsersPersonalMachine`.*
2. **An agent is switched from bound to pooled while tasks are queued on its old runtime.** Those tasks must be claimed there if it is eligible, or re-placed, but never failed as "agent runtime changed". *Test: Task 4 `TestPooledClaimOnPreviouslyBoundRuntime`, Task 5 `TestRebalanceMovesIneligibleQueuedTask`.*
3. **A run with no human originator** (autopilot schedule, webhook, a workflow move made by an agent) and **only personal machines in the pool.** The enqueue must fail with `ErrNoPoolMachine`, and a home runtime on a personal machine must be skipped. *Test: Task 2 `TestChoosePlacementNoOriginatorTeamOnly`, `TestChoosePlacementSkipsPersonalHomeWithoutOriginator`.*
4. **An older daemon that does not report max concurrency.** Capacity falls back to 20 with no error. **An older desktop client** reading responses without the pool fields falls back to the defaults. *Test: Task 6 `TestRegisterWithoutMaxConcurrentKeepsNull`, Task 2 `TestChoosePlacementDefaultCapacity`, Task 8 `schema.test.ts` cases.*
5. **One machine with both Claude Code and Codex runtimes.** Load and the per-agent cap are counted per machine (`daemon_id`), not per runtime. *Test: Task 2 `TestPoolCandidateLoadIsPerMachine` (DB), Task 4 `TestPooledConcurrencyCapIsPerMachine`.*

---

### Task 1: Schema, eligibility function, and feature flag

**Files:**
- Create: `server/migrations/808_agent_pool_placement.{up,down}.sql`. Adds to `agent`: `placement_mode TEXT NOT NULL DEFAULT 'bound'`, `pool_provider TEXT`, `pool_runtime_profile_id UUID`.
- Create: `server/migrations/809_agent_runtime_pool_role.{up,down}.sql`. Adds to `agent_runtime`: `pool_role TEXT NOT NULL DEFAULT 'none'`, `daemon_max_concurrent_tasks INTEGER`.
- Create: `server/migrations/810_task_placement.{up,down}.sql`. Adds to `agent_task_queue`: `placement JSONB` (nullable).
- Create: `server/migrations/811_pool_runtime_eligible_fn.{up,down}.sql`. The function below.
- Create: `server/migrations/812_agent_runtime_pool_idx.{up,down}.sql`. `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runtime_pool ON agent_runtime (workspace_id, pool_role) WHERE pool_role <> 'none'`.
- Create: `server/migrations/813_task_queue_pooled_queued_idx.{up,down}.sql`. `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_pooled_queued ON agent_task_queue (runtime_id) WHERE status = 'queued' AND placement IS NOT NULL`.
- Modify: `server/cmd/migrate/main.go:142` (`concurrentIndexCleanups`: add 812 and 813).
- Modify: `server/internal/featureflags/keys.go`. Add the `AgentPoolsV1 = "agent_pools_v1"` const, the `AgentPoolsV1Enabled(ctx, flags)` helper, and an entry in `frontendPublicFlags`.
- Create: `packages/core/feature-flags/keys.ts`. Add `AGENT_POOLS_V1_FLAG = "agent_pools_v1"`, re-exported from `feature-flags/index.ts`.
- Test: `server/internal/service/pool_eligibility_test.go`

**Interfaces:**
- Produces: SQL `pool_runtime_eligible(p_agent_id uuid, p_runtime_id uuid, p_originator uuid) RETURNS boolean` (`LANGUAGE sql STABLE`). It is true iff all of these hold:
  - `a.placement_mode = 'pooled'`
  - same workspace
  - `r.daemon_id IS NOT NULL`
  - `r.runtime_mode = 'local'`
  - the tool matches: if `a.pool_runtime_profile_id IS NOT NULL` then `r.profile_id = a.pool_runtime_profile_id`, else `r.profile_id IS NULL AND r.provider = a.pool_provider`
  - `r.pool_role = 'team'` **or** (`r.pool_role = 'personal' AND p_originator IS NOT NULL AND r.owner_id = p_originator`)

  It does not check online status. Placement and the rebalancer check that separately.
- Produces: sqlc `IsPoolRuntimeEligible(ctx, IsPoolRuntimeEligibleParams{AgentID, RuntimeID, OriginatorUserID}) (bool, error)` in a new `server/pkg/db/queries/pool.sql`.

- [ ] **Step 1:** Write the migrations and register 812/813 for cleanup. Each down file drops what its up file adds (`DROP FUNCTION IF EXISTS`, `DROP INDEX CONCURRENTLY IF EXISTS`, `DROP COLUMN IF EXISTS`).
- [ ] **Step 2:** Run `cd server && go test ./internal/migrations ./cmd/migrate`. Expected: PASS.
- [ ] **Step 3: Write the failing test** `TestPoolRuntimeEligible`. Use `testutil.New(pool, ws, user)` fixtures and table cases asserting `IsPoolRuntimeEligible`:
  - bound agent → false
  - pooled agent, provider match, team → true
  - provider mismatch → false
  - personal, owner == originator → true
  - personal, owner != originator → false
  - personal, originator NULL → false
  - `pool_role = 'none'` → false
  - `daemon_id` NULL → false
  - profile-based agent and a runtime with the same profile → true
  - profile-based agent and a plain runtime with the same provider → false
  - runtime in another workspace → false
- [ ] **Step 4:** Run `make up` and `make sqlc`, then `cd server && go test ./internal/service -run TestPoolRuntimeEligible`. Expected: FAIL until the query exists, then PASS.
- [ ] **Step 5:** Add the feature flag server- and client-side. Run `cd server && go test ./internal/featureflags`. Expected: PASS.
- [ ] **Step 6:** Commit: `feat(pools): schema, eligibility function, and agent_pools_v1 flag`.

### Task 2: Placement core

**Files:**
- Create: `server/internal/service/placement.go`
- Modify: `server/pkg/db/queries/pool.sql`
- Test: `server/internal/service/placement_test.go` (pure, no DB) and `server/internal/service/placement_db_test.go`

**Interfaces:**
- Consumes: `pool_runtime_eligible` (Task 1).
- Produces (all in package `service`):
  - `type PlacementRule string` with consts `PlacementHomeRuntime="home_runtime"`, `PlacementIssueMachine="issue_machine"`, `PlacementPersonal="personal"`, `PlacementTeam="team"`, `PlacementParked="parked"`.
  - `type TaskPlacement struct { Rule PlacementRule \`json:"rule"\`; PlacedAt time.Time \`json:"placed_at"\`; MovedFrom string \`json:"moved_from,omitempty"\`; MoveReason string \`json:"move_reason,omitempty"\` }`. This is stored in `agent_task_queue.placement`.
  - `type PlacementScope struct { IssueID, ChatSessionID, DocID, OriginatorUserID pgtype.UUID; FreshSession bool; ExcludeDaemonIDs []string }`
  - `type PoolCandidate struct { RuntimeID, OwnerID pgtype.UUID; DaemonID, PoolRole string; Online bool; LastSeenAt time.Time; MachineActive, MachineQueued, MachineCapacity int; HasLocalDirectory bool }`
  - `type PlacementInput struct { Candidates []PoolCandidate; HomeRuntimeID pgtype.UUID; IssueDaemonID string; OriginatorUserID pgtype.UUID; RequireLocalDirectory, FreshSession bool; ExcludeDaemonIDs []string }`
  - `type PlacementDecision struct { RuntimeID pgtype.UUID; Rule PlacementRule }`
  - `var ErrNoPoolMachine = errors.New("no machine in the pool can run this agent's tool")`
  - `var ErrNoLocalDirectoryMachine = errors.New("no machine in the pool has this project's local directory")`
  - `func choosePlacement(in PlacementInput) (PlacementDecision, error)` (pure)
  - `func (s *TaskService) placePooledTask(ctx context.Context, q *db.Queries, agent db.Agent, scope PlacementScope) (PlacementDecision, error)`
  - `func (s *TaskService) ResolveEnqueueRuntime(ctx context.Context, q *db.Queries, agent db.Agent, scope PlacementScope) (pgtype.UUID, *PlacementDecision, error)`. A bound agent returns `agent.RuntimeID` and nil.
  - `func (s *TaskService) RecordPlacement(ctx context.Context, q *db.Queries, taskID pgtype.UUID, d *PlacementDecision) error`. A no-op when `d == nil`.
  - `func AgentHasExecutionTarget(agent db.Agent) bool`. Returns `agent.RuntimeID.Valid || agent.PlacementMode == "pooled"`.
- Produces sqlc queries in `pool.sql`:
  - `ListPoolCandidateRuntimes(agent_id, originator_user_id)`. Returns the eligible runtimes with `machine_active` (dispatched/running/waiting_local_directory) and `machine_queued`, both counted across **all** runtimes sharing that `daemon_id`, plus `machine_capacity = COALESCE(r.daemon_max_concurrent_tasks, 20)`.
  - `GetAgentHomeRuntime(agent_id, issue_id, chat_session_id, doc_id)`. The runtime of that agent's most recent task in that scope with `first_dispatched_at IS NOT NULL`. For chat, fall back to `chat_session.runtime_id`.
  - `GetIssueLatestDaemonID(issue_id)`
  - `ListIssueProjectLocalDirectoryDaemonIDs(issue_id)`. Reads the project local-directory resources used at `handler/daemon.go:4729` and `handler/project.go:529`.
  - `SetTaskPlacement(id, placement jsonb)`

`choosePlacement` order (spec "Placement order"). First drop candidates whose daemon is in `ExcludeDaemonIDs`. If `RequireLocalDirectory`, keep only `HasLocalDirectory` candidates, and return `ErrNoLocalDirectoryMachine` if none remain.
1. Home runtime: when `!FreshSession`, `HomeRuntimeID` is among the candidates, and it is online, pick it even if busy.
2. Issue machine: a candidate on `IssueDaemonID` that is online with `MachineActive < MachineCapacity`.
3. Personal: an online `personal` candidate whose `OwnerID == OriginatorUserID`, even if busy.
4. Team: the online `team` candidate with the lowest `(MachineActive+MachineQueued)/MachineCapacity`. Break ties by lowest `MachineQueued`, then by `RuntimeID` string order.
5. Parked: no online candidate. Pick the candidate with the latest `LastSeenAt`, using `team`, or `personal` owned by the originator. Return `ErrNoPoolMachine` when there are no candidates.

- [ ] **Step 1: Write the failing pure tests** in `placement_test.go`:
  - `TestChoosePlacementHomeRuntimeEvenIfBusy`: home at capacity, idle team exists → `{home, PlacementHomeRuntime}`.
  - `TestChoosePlacementFreshSessionSkipsHome`
  - `TestChoosePlacementIssueMachineOnlyWithFreeCapacity`: full → falls to team; free → `PlacementIssueMachine`.
  - `TestChoosePlacementPersonalBeforeTeam`
  - `TestChoosePlacementNeverUsesOtherUsersPersonalMachine`: the only personal candidate is owned by someone else (the SQL already excludes it, but the pure function must not pick it either) → team.
  - `TestChoosePlacementNoOriginatorTeamOnly`: personal-only candidates and nil originator → `ErrNoPoolMachine`.
  - `TestChoosePlacementSkipsPersonalHomeWithoutOriginator`
  - `TestChoosePlacementLeastLoadedTeam`: loads 3/20 and 1/4 → picks 3/20.
  - `TestChoosePlacementDefaultCapacity`: capacity 20 is supplied by the query, so here assert that the ratio uses `MachineCapacity`.
  - `TestChoosePlacementParkedWhenAllOffline`
  - `TestChoosePlacementExcludesDaemons`
  - `TestChoosePlacementLocalDirectoryRestricts`: no match → `ErrNoLocalDirectoryMachine`.
- [ ] **Step 2:** Run `cd server && go test ./internal/service -run TestChoosePlacement`. Expected: FAIL (undefined).
- [ ] **Step 3:** Implement the types and `choosePlacement`.
- [ ] **Step 4:** Run the same command. Expected: PASS.
- [ ] **Step 5: Write the failing DB tests** in `placement_db_test.go`:
  - `TestPoolCandidateLoadIsPerMachine`: two runtimes, one `daemon_id`, a task on each → both rows report `machine_active = 2`.
  - `TestResolveEnqueueRuntimeBoundUnchanged`: a bound agent returns its `runtime_id` and a nil decision.
  - `TestPlacePooledTaskReturnsHomeRuntime`: a prior dispatched task of the same agent on the issue.
- [ ] **Step 6:** Add the queries, run `make sqlc`, and implement `placePooledTask` / `ResolveEnqueueRuntime` / `RecordPlacement` / `AgentHasExecutionTarget`. Run `go test ./internal/service -run 'TestPoolCandidate|TestResolveEnqueue|TestPlacePooled'`. Expected: PASS.
- [ ] **Step 7:** Commit: `feat(pools): placement core`.

### Task 3: Route every enqueue through placement

**Files (modify):**
- `server/pkg/db/queries/agent.sql`:
  - `CreateRetryTask` :576 and `CreateManualQuickCreateRetryTask` :658: add `sqlc.narg(runtime_id)`, resolved as `COALESCE(a.runtime_id, sqlc.narg(runtime_id), p.runtime_id)`.
  - `RequeueAgentTaskAfterClaimFailure` :959: leave unchanged. For pooled agents it already keeps `task.runtime_id`.
- `server/pkg/db/queries/doc_task.sql:6` `CreateDocCommentTask`: add `sqlc.narg(runtime_id)` as `COALESCE(a.runtime_id, sqlc.narg(runtime_id))`.
- `server/internal/service/task.go` call sites: 1449/1503, 1476, 1631/1662, 1838/1855/1885, 1968, 2286, 2660, 5807, 6310, 7512. Also the `!agent.RuntimeID.Valid` gates at 1419, 1601, 1775, 1942, 2084, 2229, 2621, 7161.
- Other service files:
  - `task_reassign.go`: 114, 257
  - `workflow_squad_handoff.go`: 44
  - `autopilot.go`: 1134
  - `chat_wakeup_dispatch.go`: 53, 83
  - `chat_supplement.go`: 43, where `task.RuntimeID` is already correct, so leave it
  - `doc_task.go`: 56, 112
  - `issue_wakeup.go`: 654, 1066, 1403, 1551
  - `issue_wakeup_system.go`: 321, 756
  - `app_decision.go`: 32, 57
  - `issue_trigger.go`: 181
- `server/internal/service/agent_ready.go`: `AgentReadiness` :132–157
- Handler gates to switch to `service.AgentHasExecutionTarget`:
  - `agent_runtime_skills.go`: 110, 146
  - `autopilot.go`: 1918, 1954
  - `comment.go`: 3075, 3274, 3365
  - `doc_task.go`: 94
  - `issue.go`: 4850
  - `mika_onboarding.go`: 114
  - `squad.go`: 502
  - `task_supplement.go`: 254
- SQL `agent.sql:2304` (`source_agent.runtime_id IS NOT NULL`): OR in `source_agent.placement_mode = 'pooled'`.
- Test: `server/internal/service/pool_enqueue_test.go`

**Interfaces:**
- Consumes: `ResolveEnqueueRuntime`, `RecordPlacement`, `AgentHasExecutionTarget`, `ErrNoPoolMachine`, `ErrNoLocalDirectoryMachine` (Task 2).
- Produces: `service.ReasonAgentPoolNoMachine` (a new readiness reason string, `"agent_pool_no_machine"`). Pooled readiness is ready iff `ListPoolCandidateRuntimes` for the actor returns at least one row; online status is not required, matching how bound agents on offline runtimes still queue.

Rule for each insert site: compute the scope from the same values the insert already uses (issue, chat session, doc, originator, and `FreshSession = force_fresh_session || fresh_rerun`). Then call `ResolveEnqueueRuntime`, pass the returned runtime as the insert's `RuntimeID`, and call `RecordPlacement` in the same transaction. Retry sites pass the scope of the parent task. A placement error propagates as the enqueue error. A site that only *gates* on a runtime switches to `AgentHasExecutionTarget`. A site that *compares* `agent.RuntimeID` with a task or candidate runtime (`issue_wakeup.go:1066`) uses `IsPoolRuntimeEligible` for pooled agents.

- [ ] **Step 1: Write the failing tests** in `pool_enqueue_test.go`, one per insert family. Each asserts a pooled agent's task gets an eligible team runtime and a non-null `placement` with the expected rule:
  - `TestPooledIssueEnqueuePlacesOnTeam`
  - `TestPooledMentionEnqueue`
  - `TestPooledChatEnqueueUsesChatHome`
  - `TestPooledQuickCreateEnqueue`
  - `TestPooledAutopilotRunOnlyTeamOnly` (originator NULL)
  - `TestPooledWakeupEnqueue`
  - `TestPooledDocCommentEnqueue`
  - `TestPooledRetryReplaces`: the parent's runtime is offline, so the retry lands on another team runtime and its `session_id` is cleared.
  - `TestPooledWorkflowHandoffReturnsToHomeRuntime`: agent A works the issue on runtime X, agent B runs on Y, then A is re-enqueued while X is busy → A lands on X with rule `home_runtime`.
  - `TestPooledEnqueueNoMachineErrors`
  - `TestPooledReadiness`: no candidates → `ReasonAgentPoolNoMachine`; one offline team runtime → ready.
- [ ] **Step 2:** Run `cd server && go test ./internal/service -run TestPooled`. Expected: FAIL.
- [ ] **Step 3:** Change the three SQL queries, run `make sqlc`, and update every site listed above.
- [ ] **Step 4:** Run `cd server && go test ./internal/service -run TestPooled`. Expected: PASS. Then run `make test`. Expected: PASS, with no bound-agent regressions.
- [ ] **Step 5:** Commit: `feat(pools): place pooled tasks at every enqueue site`.

### Task 4: Claim path accepts pooled tasks

**Files (modify):**
- `server/pkg/db/queries/agent.sql`: in the fences at 868 (`ClaimAgentTask`), 1018 (`ReclaimStaleDispatchedTaskForRuntime`), 1069, 1120, 2399 and 2518, replace `a.runtime_id = atq.runtime_id` with `(a.runtime_id = atq.runtime_id OR (a.placement_mode = 'pooled' AND pool_runtime_eligible(a.id, atq.runtime_id, atq.originator_user_id)))`. In the owner fence at 1020–1027, OR in `a.placement_mode = 'pooled'`.
- `server/pkg/db/queries/pool.sql`: add `CountAgentActiveTasksOnMachine(agent_id, runtime_id) int64`, which counts that agent's active tasks on runtimes sharing the claiming runtime's `daemon_id`.
- `server/internal/service/task.go` `claimTask` :3912.
  - For pooled agents:
    - skip the `no_runtime` / `runtime_mismatch` returns (:3939, :3949) and require `IsPoolRuntimeEligible`, otherwise return the new outcome `"pool_ineligible"`
    - replace `CountRunningTasks` (:3955) with `CountAgentActiveTasksOnMachine`
  - The runtime-wide cap at :3980 stays.
- `server/internal/handler/daemon.go`:
  - In `finalizeClaimDelivery` :2725/:2731 and `buildClaimedTaskResponse` :3283/:3297, for pooled agents replace the runtime-equality check and the `RuntimeAllowsUser(locked, agent.OwnerID)` check with `IsPoolRuntimeEligible(agent, task.RuntimeID, task.OriginatorUserID)`. A failure reuses `error_runtime_access_denied`.
  - Requesting-user identity (:2748–2763) is unchanged: the runtime owner (spec, "Identity and credit").
- Test: `server/internal/service/pool_claim_test.go` and `server/internal/handler/pool_claim_delivery_test.go`

**Interfaces:**
- Consumes: `IsPoolRuntimeEligible` (Task 1), placement (Task 2).
- Produces: claim outcome string `"pool_ineligible"`.

- [ ] **Step 1: Write the failing tests:**
  - `TestPooledClaimOnEligibleTeamRuntime`
  - `TestPooledClaimRejectedAfterPoolRoleNone`: role set to `none` after enqueue → `pool_ineligible`, the task stays queued.
  - `TestPooledClaimOnPreviouslyBoundRuntime`: agent switched bound→pooled, the old runtime is team → claimed.
  - `TestPooledConcurrencyCapIsPerMachine`: `max_concurrent_tasks=1`, one active task on machine M1 → claim on M2 succeeds, claim on M1 → `no_capacity`.
  - `TestPooledReclaimStaleDispatched`
  - `TestBoundClaimFenceUnchanged`: copy the cases from `runtime_claim_access_test.go` for bound agents and assert they are identical.
  - Handler `TestPooledClaimDeliveryPersonalRuntimeOwnerIsOriginator`: deliverable. `TestPooledClaimDeliveryPersonalRuntimeOtherOriginator` → `error_runtime_access_denied`.
- [ ] **Step 2:** Run `cd server && go test ./internal/service ./internal/handler -run 'TestPooledClaim|TestPooledConcurrency|TestPooledReclaim|TestBoundClaimFence'`. Expected: FAIL.
- [ ] **Step 3:** Implement the SQL fences (`make sqlc`), the `claimTask` change, and the handler checks.
- [ ] **Step 4:** Run the same command. Expected: PASS. Then run `make test`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(pools): claim path accepts eligible pooled tasks`.

### Task 5: Rebalancer

**Files:**
- Create: `server/internal/service/pool_rebalance.go`
- Create: `server/cmd/server/pool_rebalance_sweeper.go`, modelled on `source_context_sweeper.go` with `runPeriodicSweep` (`runtime_sweeper.go:134`)
- Modify: `server/cmd/server/main.go:790–804` (start it)
- Modify: `server/pkg/db/queries/pool.sql`
- Test: `server/internal/service/pool_rebalance_test.go` (pure plus DB) and `server/internal/service/pool_rebalance_deadlock_test.go`

**Interfaces:**
- Consumes: `placePooledTask`, `TaskPlacement`, `notifyRuntimeMayHaveWork` (`task.go:8093`).
- Produces:
  - `const poolRebalanceInterval = 20 * time.Second`, `poolHomeOfflineGrace = 10 * time.Minute`, `poolOfflineGrace = 60 * time.Second`, `poolBusyWait = 60 * time.Second`, `poolRebalanceBudget = 200`
  - `type RebalanceCandidate struct { TaskID, AgentID, RuntimeID pgtype.UUID; DaemonID string; Placement TaskPlacement; QueuedSince time.Time; RuntimeOnline bool; RuntimeLastSeen time.Time; StillEligible bool; MachineActive, MachineCapacity int; FreeTeamCapacityElsewhere bool }`
  - `func rebalanceAction(c RebalanceCandidate, now time.Time) (move bool, reason string, excludeCurrentDaemon bool)` (pure)
  - `func (s *TaskService) RebalancePooledQueue(ctx context.Context, now time.Time, limit int) (moved int, err error)`
  - `func (s *TaskService) RelocatePooledQueuedTasks(ctx context.Context, runtimeIDs []pgtype.UUID, reason string) (moved int, err error)`. Moves every queued pooled task on those runtimes, excluding their daemons. Tasks 6 and 7 use it.
  - sqlc `ListPooledQueuedTasksForRebalance(limit)` and `MovePooledQueuedTask(id, old_runtime_id, new_runtime_id, placement) :execrows`, which is `UPDATE ... WHERE id=$1 AND status='queued' AND runtime_id=$2`.

`rebalanceAction` rules, checked in order. `QueuedSince` is `Placement.PlacedAt`.
1. `!StillEligible` → move `"ineligible"`, exclude current.
2. Offline (`!RuntimeOnline`, measured from `RuntimeLastSeen`): home-runtime placement and offline ≥ 10m → move `"home_offline"`, exclude current; personal or team or parked placement and offline ≥ 60s → move `"offline"`, exclude current.
3. Busy: `Rule == team`, `now-QueuedSince ≥ 60s`, `MachineActive ≥ MachineCapacity`, and `FreeTeamCapacityElsewhere` → move `"busy"`, exclude current.
4. Parked and an eligible runtime is now online → move `"unparked"`. This is covered by rule 2 because a parked task's runtime is offline.
5. Otherwise, no move.

Home-runtime and personal placements never move for busyness. A move re-runs placement with `FreshSession=true` when the daemon is excluded, then does the CAS update. It writes `placement = {rule: <new>, placed_at: now, moved_from: <old runtime id>, move_reason: reason}` and calls `notifyRuntimeMayHaveWork(new)`. If the CAS affects zero rows, skip it, because a claim won.

- [ ] **Step 1: Write the failing pure tests:**
  - `TestRebalanceActionHomeWaitsUnderTenMinutes`
  - `TestRebalanceActionHomeMovesAfterTenMinutes`
  - `TestRebalanceActionPersonalOffline60s`
  - `TestRebalanceActionTeamBusyMoves`
  - `TestRebalanceActionHomeNeverMovesForBusy`
  - `TestRebalanceActionPersonalNeverMovesForBusy`
  - `TestRebalanceActionIneligibleMovesImmediately`
- [ ] **Step 2: Write the failing DB tests:**
  - `TestRebalanceMovesIneligibleQueuedTask`
  - `TestRebalanceNeverMovesToOtherUsersPersonalMachine`
  - `TestRebalanceCASLosesToClaim`: claim first, then move → 0 rows, the task stays dispatched on the original runtime.
  - `TestRelocatePooledQueuedTasksExcludesRuntime`
- [ ] **Step 3: Write the interleaving test** `TestRebalanceMoveVsClaimNoDeadlock`, modelled on `handler/chat_send_claim_deadlock_test.go`. A claim transaction holds the `agent` lock while the rebalancer moves the same task. Assert there is no deadlock and exactly one wins.
- [ ] **Step 4:** Run `cd server && go test ./internal/service -run 'TestRebalance|TestRelocate'`. Expected: FAIL.
- [ ] **Step 5:** Implement the queries (`make sqlc`), the service, and the sweeper, and wire it in `main.go`.
- [ ] **Step 6:** Run the same command. Expected: PASS. Then run `make test`. Expected: PASS.
- [ ] **Step 7:** Commit: `feat(pools): rebalance stranded queued pooled tasks`.

### Task 6: Runtime pool role, capacity reporting, and lifecycle

**Files (modify):**
- `server/internal/handler/runtime.go`. In `UpdateAgentRuntimeRequest` :479 add `PoolRole *string \`json:"pool_role"\``. In `UpdateAgentRuntime` :530:
  - accept `"none"|"team"|"personal"`
  - owner-only (`isRuntimeOwner`), otherwise 403
  - feature flag enabled, otherwise 404
  - reject runtimes with a null `daemon_id` or `runtime_mode <> 'local'` with 400
  - apply the role to every runtime on that machine owned by the same owner (`UpdateAgentRuntimePoolRoleForMachine`)
  - then call `RelocatePooledQueuedTasks` for any runtime whose role narrowed
  - include `pool_role` in the runtime response
- `server/pkg/db/queries/pool.sql`. Add `UpdateAgentRuntimePoolRoleForMachine(workspace_id, daemon_id, owner_id, pool_role) RETURNING id` and `SetDaemonMaxConcurrentTasks(workspace_id, daemon_id, value)`.
- `server/pkg/db/queries/runtime.sql`:
  - `ListNonOwnerActiveTasksByRuntime` :409, `…ForUpdate` :421, `CancelNonOwnerTasksByRuntime` :456, `UnbindNonOwnerAgentsFromRuntime` :519: add `AND a.placement_mode <> 'pooled'`. Visibility changes no longer touch pooled agents.
  - GC `ListStaleOfflineRuntimeGCCandidates` :646 and `IsAgentRuntimeEligibleForGC` :677: add `AND r.pool_role = 'none'`.
- `server/internal/service/runtime_teardown.go:73` `TeardownRuntime`: before its transaction, call `RelocatePooledQueuedTasks(ctx, []pgtype.UUID{runtimeID}, "runtime_deleted")`. A pooled task enqueued in the gap is cancelled by the existing teardown, which is an acceptable race; note it in a comment.
- `server/internal/handler/daemon.go:340` `DaemonRegisterRequest`: add `MaxConcurrentTasks int \`json:"max_concurrent_tasks,omitempty"\``. In `DaemonRegister` :608, after the upserts, call `SetDaemonMaxConcurrentTasks` when the value is > 0.
- `server/internal/daemon/` register payload builders (`daemon.go:3171`, `:3216`): send `cfg.MaxConcurrentTasks`.
- Tests: `server/internal/handler/runtime_pool_role_test.go`, `server/internal/handler/daemon_register_capacity_test.go`, `server/internal/service/runtime_teardown_pool_test.go`

**Interfaces:**
- Consumes: `RelocatePooledQueuedTasks` (Task 5).
- Produces: the runtime JSON field `pool_role: "none"|"team"|"personal"` and the PATCH `/api/runtimes/:id` body field `pool_role`.

- [ ] **Step 1: Write the failing tests:**
  - `TestUpdateRuntimePoolRoleOwnerOnly`: an admin who is not the owner → 403.
  - `TestUpdateRuntimePoolRoleAppliesToMachine`
  - `TestUpdateRuntimePoolRoleRejectsCloudRuntime`
  - `TestUpdateRuntimePoolRoleFlagOff404`
  - `TestPoolRoleNarrowingRelocatesQueued`
  - `TestVisibilityPrivateDoesNotCancelPooledTasks`
  - `TestRuntimeGCSkipsPoolMembers`
  - `TestRegisterReportsMaxConcurrent`
  - `TestRegisterWithoutMaxConcurrentKeepsNull`
  - `TestRegisterDoesNotResetPoolRole`
  - `TestTeardownRelocatesQueuedPooledTasks`
- [ ] **Step 2:** Run `cd server && go test ./internal/handler ./internal/service -run 'PoolRole|VisibilityPrivateDoesNot|GCSkipsPool|RegisterReports|RegisterWithout|RegisterDoesNot|TeardownRelocates'`. Expected: FAIL.
- [ ] **Step 3:** Implement, run `make sqlc`, and update the daemon payload.
- [ ] **Step 4:** Run the same command. Expected: PASS. Then run `make test`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(pools): runtime pool role, capacity reporting, lifecycle`.

### Task 7: Agent API for pooled placement and machine-local skills

**Files (modify):**
- `server/internal/handler/agent.go`:
  - `AgentResponse` :57: add `PlacementMode string \`json:"placement_mode"\``, `PoolProvider *string \`json:"pool_provider"\``, `PoolRuntimeProfileID *string \`json:"pool_runtime_profile_id"\``, `PoolMachinesOnline int \`json:"pool_machines_online"\``.
  - `agentToResponse` :165: for pooled agents, set `RuntimeBound=true`.
  - `loadAgentRuntimeAvailability` :1237: for pooled agents, report online when any eligible runtime for the viewing user is online.
- `CreateAgentRequest` :1501 / `CreateAgent` :1587:
  - accept `placement_mode`, `pool_provider`, `pool_runtime_profile_id`
  - `runtime_id` is required only when bound (:1611)
  - pooled requires the flag (else 400) and exactly one of provider or profile
  - the profile must exist in the workspace
- `UpdateAgentRequest` :1935 / `UpdateAgent` :2176:
  - **bound→pooled:** inside the existing locked rebind block (:2728–2740), set `runtime_id = NULL` and the pool fields, and leave queued tasks as they are (the rebalancer handles ineligible ones).
  - **pooled→bound:** requires `runtime_id`, then follows the existing rebind path, including `ReassignPendingAgentTasksToRuntime`.
  - **Changing a pooled agent's tool:** call `RelocatePooledQueuedTasks` for its queued tasks after commit.
- `server/internal/handler/daemon.go:3426` `TaskAgentData`: add `IgnoreRuntimeLocalSkills bool \`json:"ignore_runtime_local_skills,omitempty"\``, set to true for pooled agents. Send `DisabledRuntimeSkills` empty for them.
- `server/internal/daemon/types.go:291` (add the field) and `server/internal/daemon/execenv/execenv.go`: where runtime-local skills are inherited (`hydrateCodexSkillsTracked` :687/:695, `prepareClaudeSkillSettings` :1000/:1017), treat `IgnoreRuntimeLocalSkills` as "disable every runtime-local skill" through the same mechanism the denylist uses.
- Tests: `server/internal/handler/agent_pooled_test.go`, `server/internal/daemon/execenv/pooled_skills_test.go`

**Interfaces:**
- Consumes: Tasks 2, 5, 6.
- Produces: agent JSON fields `placement_mode`, `pool_provider`, `pool_runtime_profile_id`, `pool_machines_online`. Create/update request fields with the same names.

- [ ] **Step 1: Write the failing tests:**
  - `TestCreatePooledAgentWithoutRuntime`
  - `TestCreatePooledAgentFlagOff400`
  - `TestCreatePooledAgentRequiresOneTool`
  - `TestUpdateBoundToPooledClearsRuntimeKeepsQueued`
  - `TestUpdatePooledToBoundRequiresRuntime`
  - `TestPooledAgentResponseFields`
  - `TestPooledClaimPayloadIgnoresRuntimeSkills`
  - execenv `TestIgnoreRuntimeLocalSkillsDisablesAll`, for both Claude and Codex, asserting that no runtime-local skill reaches the prepared environment.
- [ ] **Step 2:** Run `cd server && go test ./internal/handler ./internal/daemon/execenv -run 'Pooled|IgnoreRuntimeLocalSkills'`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the same command. Expected: PASS. Then run `make test`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(pools): agent API for pooled placement`.

### Task 8: Frontend core (types, schemas, API, flag)

**Files (modify):**
- `packages/core/types/agent.ts`:
  - `Agent` :596: add optional `placement_mode?: "bound" | "pooled"`, `pool_provider?: string | null`, `pool_runtime_profile_id?: string | null`, `pool_machines_online?: number`.
  - `CreateAgentRequest` :781: `runtime_id` becomes optional, plus the three pool fields.
  - `UpdateAgentRequest` :880: add the pool fields.
  - `RuntimeDevice` :65: add `pool_role: RuntimePoolRole` and `export type RuntimePoolRole = "none" | "team" | "personal"`.
- `packages/core/runtimes/schema.ts`: in `AgentRuntimeSchema` :4, add `pool_role: z.enum(["none","team","personal"]).catch("none")`; add it to `EMPTY_RUNTIME` :26.
- `packages/core/api/schemas.ts:2528` `AgentTaskSchema`: add `placement: z.object({ rule: z.string().catch(""), moved_from: z.string().optional().catch(undefined), move_reason: z.string().optional().catch(undefined) }).nullable().catch(null)`.
- `packages/core/api/client.ts`: `updateRuntime` :3188 patch type gains `pool_role`; `packages/core/runtimes/mutations.ts:79`, same.
- Create: `packages/core/agents/placement.ts` with `export function agentPlacementMode(agent: Agent): "bound" | "pooled"`. It returns `"pooled"` only when `agent.placement_mode === "pooled"`.
- `packages/core/agents/runtime-binding.ts:9` `isAgentRuntimeBound`: return true when `agentPlacementMode(agent) === "pooled"`.
- `packages/core/agents/draft.ts:224` `buildCreateAgentRequest`: support a pooled draft (no `runtime_id`, pool fields set).
- Tests: `packages/core/runtimes/schema.test.ts`, new `packages/core/agents/placement.test.ts`, `packages/core/agents/runtime-binding.test.ts` (create it if absent), and the draft tests next to `draft.ts`.

**Interfaces:**
- Consumes: the JSON fields from Tasks 6 and 7.
- Produces: `RuntimePoolRole`, `agentPlacementMode`, `AGENT_POOLS_V1_FLAG` (Task 1), the extended `updateRuntime` patch, and the pooled `buildCreateAgentRequest`.

- [ ] **Step 1: Write the failing tests:**
  - `schema.test.ts` "runtime pool role": a missing `pool_role` → `"none"`; an unknown value `"cluster"` → `"none"`; `"team"` is preserved.
  - An `AgentTaskSchema` malformed `placement` → `null`.
  - `placement.test.ts`: a missing field → `"bound"`; `"pooled"` → `"pooled"`; an unknown value → `"bound"`.
  - `isAgentRuntimeBound` is true for a pooled agent with `runtime_id: ""`.
  - `buildCreateAgentRequest` for a pooled draft omits `runtime_id`.
- [ ] **Step 2:** Run `pnpm --filter @multica/core test -- schema placement runtime-binding draft`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run the same command, then `pnpm typecheck`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(pools): core types and schemas for pooled agents`.

### Task 9: Frontend views and i18n

**Files (modify):**
- **Runtimes:**
  - `packages/views/runtimes/components/runtime-detail.tsx`: in `RuntimeProperties` :315, add a "Pool role" `ObjectPanelSection` between Visibility (:395) and concurrency (:406).
    - The owner sees a select (Not in pool / Team server / Personal: my runs only). Others see a readout.
    - Only shown when `useFeatureEnabled(AGENT_POOLS_V1_FLAG)` is on and the runtime is local with a machine.
    - Choosing Team server shows the consequence line from the spec.
  - `runtime-detail-page.tsx` `MachineProperties` :495: the same readout or control at machine level (it applies to all of the owner's runtimes on the machine).
  - Create: `packages/views/runtimes/components/runtime-pool-role.tsx`, a shared `RuntimePoolRoleControl` used by both.
- **Agent settings:** `packages/views/agents/components/inspector/runtime-picker.tsx:43` and `agent-properties-panel.tsx:129`.
  - When the flag is on, offer "Pool" alongside the runtimes.
  - In pool mode, show a tool picker (providers present among the workspace runtimes) and "N machines online" from `pool_machines_online`.
  - Save through the existing `handleUpdate` in `agent-detail-page.tsx:234`.
  - `use-execution-controls.ts`: model discovery for a pooled agent uses the first online eligible runtime for its tool, or disables discovery if none.
- **Agent creation:**
  - `create/runtime-choice-list.tsx:528` / `runtime-choice.ts`: a "Run on pool" choice when the flag is on.
  - `use-create-agent-form.ts` and `use-create-agent-submit.ts:85`: allow a pooled draft past the `!runtimeId` early return.
  - `manual-create-agent-page.tsx:289` `RuntimeSummaryCard`: a pool summary.
- **Runs:**
  - `packages/views/common/task-transcript/agent-transcript-dialog.tsx:1128-1139`: add a row "Moved from <machine> (<reason>)" when `task.placement?.moved_from` is set.
  - `packages/views/issues/components/inline-comment-run.tsx:453`: resolve the runtime from `task.runtime_id`, not `agent.runtime_id`.
- **i18n:** add keys under `runtimes.detail.pool_role_*`, `agents.*pool*` and `issues.transcript.details_moved*` in all 9 locales under `packages/views/locales/`.
- **Tests:**
  - Create `runtime-pool-role.test.tsx`, modelled on `runtime-detail-visibility.test.tsx`.
  - Extend `agents/components/inspector/runtime-picker.test.tsx`, `create/runtime-choice-list.test.tsx` and `create/use-create-agent-submit.test.tsx`.

**Interfaces:**
- Consumes: Task 8 exports.

- [ ] **Step 1: Write the failing tests:**
  - The pool role control renders for the owner with the flag on, is hidden with the flag off, is a readout for non-owners, and calls `updateRuntime` with `{ pool_role: "team" }`.
  - The runtime picker shows the Pool option only with the flag on.
  - Choosing Pool plus a tool calls `updateAgent` with `{ placement_mode: "pooled", pool_provider }`.
  - The create flow submits a pooled agent without `runtime_id`.
  - The transcript shows the moved row when `placement.moved_from` is set.
- [ ] **Step 2:** Run `pnpm --filter @multica/views test -- runtime-pool-role runtime-picker runtime-choice-list use-create-agent-submit agent-transcript`. Expected: FAIL.
- [ ] **Step 3:** Implement the components and the 9-locale strings.
- [ ] **Step 4:** Run the same command. Expected: PASS. Then run `pnpm typecheck && pnpm lint && pnpm test && pnpm check:ui-tokens`. Expected: PASS, including the locale parity tests.
- [ ] **Step 5:** Commit: `feat(pools): pool role and pooled agent UI`.

### Task 10: End-to-end verification

**Files:** none new, unless a gap is found.

- [ ] **Step 1:** Run `make check`. Expected: PASS.
- [ ] **Step 2:** Run `node scripts/check-migration-numbers.mjs --head HEAD` after `git fetch upstream`. Expected: no collisions; renumber 808–813 if needed and re-run Task 1's migration tests.
- [ ] **Step 3: Manual smoke with flag on** (`FF_AGENT_POOLS_V1=true`, `make up`), using two local daemon profiles (`multica --profile a daemon start`, `--profile b`) as two machines:
  1. Set both to Team server. Create a pooled Claude Code agent and assign two issues: the runs land on different machines.
  2. Stop profile a: a queued run on a moves to b within ~80s.
  3. Comment on the first issue for the same agent: it returns to its home runtime.
  4. Set b to Personal: a run triggered by another member never lands on b.

  Record the results in the PR description.
- [ ] **Step 4:** Commit any fixes: `fix(pools): <what>`.
