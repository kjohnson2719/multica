package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	// poolHomeOfflineGrace is how long a task placed on its home runtime waits
	// for that machine to come back before it is re-placed with a fresh session.
	poolHomeOfflineGrace = 10 * time.Minute
	// poolOfflineGrace rides out heartbeat flaps for every other placement.
	poolOfflineGrace = 60 * time.Second
	// poolBusyWait is how long a team placement waits on a full machine before
	// it moves to a team machine with a free slot.
	poolBusyWait = 60 * time.Second
	// poolStrandedFailAfter is how long an ineligible task may have nowhere
	// to go before it fails with agent_pool_no_machine.
	poolStrandedFailAfter = 10 * time.Minute
)

// poolStrandedError is the error text of a task failed for having no machine
// in the pool (the agent_pool_no_machine dispatch message).
const poolStrandedError = "no machine in the pool can run this agent's tool"

// errPoolMoveNowhere reports that re-placement found no machine for the task.
var errPoolMoveNowhere = errors.New("no other machine in the pool qualifies")

// Rebalance move reasons, recorded in placement.move_reason.
const (
	rebalanceReasonIneligible  = "ineligible"
	rebalanceReasonHomeOffline = "home_offline"
	rebalanceReasonOffline     = "offline"
	rebalanceReasonBusy        = "busy"
)

var errPoolRebalanceNoTx = errors.New("pool rebalance needs a transaction starter")

// RebalanceCandidate is one queued pooled task with the facts the rebalancer
// decides on. QueuedSince is Placement.PlacedAt.
type RebalanceCandidate struct {
	TaskID, AgentID, RuntimeID pgtype.UUID
	DaemonID                   string
	// Status is queued or deferred; a deferred task moves (keeping its
	// status) for ineligibility or an offline runtime, never for busyness.
	Status          string
	RuntimePoolRole string
	Placement       TaskPlacement
	QueuedSince     time.Time
	RuntimeOnline   bool
	RuntimeLastSeen time.Time
	StillEligible   bool
	// FullForAgent: a claim on the task's runtime would refuse it for
	// capacity (machine full, the agent at its per-machine cap there, or the
	// runtime at its own cap).
	FullForAgent              bool
	FreeTeamCapacityElsewhere bool
}

// rebalanceAction decides whether a pending pooled task should move. Rules, in
// order: an ineligible runtime moves at once; an offline runtime moves after
// its grace (10 minutes for a home-runtime placement, 60 seconds otherwise);
// a queued team placement (or an issue-machine placement on a team runtime)
// that waited 60 seconds on a machine that is full for its agent moves when
// another team machine is not. Home-runtime and personal placements never
// move for busyness. A parked task's runtime is offline, so the offline rule
// also unparks it once something is online. Offline and busy moves exclude
// the current machine. An ineligible move does not: placement only offers
// eligible runtimes, so the current one is already out, and another runtime
// on the same machine (e.g. its other tool after the agent's tool changed) is
// a valid target.
func rebalanceAction(c RebalanceCandidate, now time.Time) (move bool, reason string, excludeCurrentDaemon bool) {
	if !c.StillEligible {
		return true, rebalanceReasonIneligible, false
	}
	if !c.RuntimeOnline {
		offline := now.Sub(c.RuntimeLastSeen)
		if c.Placement.Rule == PlacementHomeRuntime {
			if offline >= poolHomeOfflineGrace {
				return true, rebalanceReasonHomeOffline, true
			}
			return false, "", false
		}
		if offline >= poolOfflineGrace {
			return true, rebalanceReasonOffline, true
		}
		return false, "", false
	}
	busyRule := c.Placement.Rule == PlacementTeam ||
		(c.Placement.Rule == PlacementIssueMachine && c.RuntimePoolRole == "team")
	if busyRule && c.Status != "deferred" &&
		now.Sub(c.QueuedSince) >= poolBusyWait &&
		c.FullForAgent &&
		c.FreeTeamCapacityElsewhere {
		return true, rebalanceReasonBusy, true
	}
	return false, "", false
}

// storedPlacement decodes a task's placement. A task with none (queued before
// its agent switched to pooled) reads as a team placement made at createdAt.
func storedPlacement(raw []byte, createdAt time.Time) TaskPlacement {
	var p TaskPlacement
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	if p.Rule == "" {
		p.Rule = PlacementTeam
	}
	if p.PlacedAt.IsZero() {
		p.PlacedAt = createdAt
	}
	return p
}

// pooledMove is one attempted re-placement of a queued pooled task.
type pooledMove struct {
	TaskID, AgentID, RuntimeID    pgtype.UUID
	IssueID, ChatSessionID, DocID pgtype.UUID
	// PoolOriginator is the task's stored pool originator
	// (placementPoolOriginator): it decides which personal machines the new
	// placement may use and is carried over to it. Invalid means team only.
	PoolOriginator pgtype.UUID
	// Exclude re-places away from ExcludeDaemonIDs.
	Exclude          bool
	ExcludeDaemonIDs []string
	// FreshSession places without the home-runtime preference. Every move
	// lands on a different runtime, so the run starts a fresh session there.
	FreshSession bool
	Reason       string
	// AllowPark lets the move land on an offline machine. Without it a move
	// that could only park the task again leaves it where it is.
	AllowPark bool
	// RequireFreeSlot accepts only an online team machine with a free slot
	// (a busy move must not trade one full machine for another).
	RequireFreeSlot bool
}

// poolRebalanceCursor rotates the rebalancer through its candidates: each
// round resumes after the last task the previous round reached, so tasks that
// fail to move (no machine can take them) cannot stay ahead of movable ones
// and hold the round limit forever. The zero value is ready to use.
type poolRebalanceCursor struct {
	mu    sync.Mutex
	after pgtype.UUID
}

func (c *poolRebalanceCursor) get() pgtype.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.after
}

func (c *poolRebalanceCursor) set(after pgtype.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.after = after
}

// movePooledQueuedTask re-places one pending (queued or deferred) pooled task
// and moves it with a compare-and-set, keeping its status. It returns the new
// runtime, or an invalid UUID when the task stays: a claim or another move
// won, the agent is no longer pooled, or no other machine qualifies — the
// last also returns errPoolMoveNowhere.
//
// Lock order (MUL-9501): the agent row first (LockAgentForTaskEnqueue, the
// enqueue lock, which waits out a claim's FOR UPDATE and an UpdateAgent
// rebind), then the task row in the CAS update. Placement reads take no locks.
func (s *TaskService) movePooledQueuedTask(ctx context.Context, m pooledMove, now time.Time) (pgtype.UUID, error) {
	var moved pgtype.UUID
	var rule PlacementRule
	nowhere := false
	err := s.runInTx(ctx, func(q *db.Queries) error {
		if _, err := q.LockAgentForTaskEnqueue(ctx, m.AgentID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("lock agent: %w", err)
		}
		agent, err := q.GetAgent(ctx, m.AgentID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("load agent: %w", err)
		}
		if agent.PlacementMode != "pooled" {
			return nil
		}

		poolOriginator := m.PoolOriginator
		scope := PlacementScope{
			IssueID:          m.IssueID,
			ChatSessionID:    m.ChatSessionID,
			DocID:            m.DocID,
			OriginatorUserID: poolOriginator,
			FreshSession:     m.FreshSession,
			RequireFreeSlot:  m.RequireFreeSlot,
		}
		if m.Exclude {
			scope.ExcludeDaemonIDs = m.ExcludeDaemonIDs
		}
		d, err := s.placePooledTask(ctx, q, agent, scope)
		if isPlacementErr(err) {
			slog.Info("pooled task stays: no other machine qualifies",
				"task_id", util.UUIDToString(m.TaskID), "runtime_id", util.UUIDToString(m.RuntimeID),
				"reason", m.Reason, "error", err)
			nowhere = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("re-place task: %w", err)
		}
		if d.RuntimeID == m.RuntimeID {
			return nil
		}
		if d.Rule == PlacementParked && !m.AllowPark {
			return nil
		}

		placement := TaskPlacement{
			Rule:       d.Rule,
			PlacedAt:   now.UTC(),
			MovedFrom:  util.UUIDToString(m.RuntimeID),
			MoveReason: m.Reason,
		}
		if poolOriginator.Valid {
			placement.PoolOriginator = util.UUIDToString(poolOriginator)
		}
		payload, err := json.Marshal(placement)
		if err != nil {
			return err
		}
		n, err := q.MovePooledQueuedTask(ctx, db.MovePooledQueuedTaskParams{
			ID:           m.TaskID,
			OldRuntimeID: m.RuntimeID,
			NewRuntimeID: d.RuntimeID,
			Placement:    payload,
		})
		if err != nil {
			return fmt.Errorf("move task: %w", err)
		}
		if n == 0 {
			// A claim (or another move) got there first.
			return nil
		}
		moved, rule = d.RuntimeID, d.Rule
		return nil
	})
	if err != nil {
		return pgtype.UUID{}, err
	}
	if nowhere {
		return pgtype.UUID{}, errPoolMoveNowhere
	}
	if !moved.Valid {
		return pgtype.UUID{}, nil
	}
	taskID := util.UUIDToString(m.TaskID)
	slog.Info("pooled task moved",
		"task_id", taskID,
		"agent_id", util.UUIDToString(m.AgentID),
		"from_runtime_id", util.UUIDToString(m.RuntimeID),
		"to_runtime_id", util.UUIDToString(moved),
		"rule", string(rule),
		"reason", m.Reason,
	)
	s.notifyRuntimeMayHaveWork(moved, taskID)
	return moved, nil
}

// RebalancePooledQueue moves stranded queued pooled tasks: up to limit
// candidates per round, in task-id order resuming where the previous round
// stopped (wrapping to the start once a round reaches the end). A task no other machine can take stays where it is;
// one task's error is logged and the round continues.
func (s *TaskService) RebalancePooledQueue(ctx context.Context, now time.Time, limit int) (moved int, err error) {
	return s.rebalancePooledQueue(ctx, now, limit, pgtype.UUID{})
}

// rebalancePooledQueue is RebalancePooledQueue, optionally limited to one
// workspace (tests use that to stay within their own fixture rows).
func (s *TaskService) rebalancePooledQueue(ctx context.Context, now time.Time, limit int, workspaceID pgtype.UUID) (int, error) {
	if s.TxStarter == nil {
		return 0, errPoolRebalanceNoTx
	}
	if limit <= 0 {
		return 0, nil
	}
	rows, err := s.Queries.ListPooledQueuedTasksForRebalance(ctx, db.ListPooledQueuedTasksForRebalanceParams{
		WorkspaceID:       workspaceID,
		AfterTaskID:       s.poolRebalance.get(),
		HomeOfflineBefore: pgtype.Timestamptz{Time: now.Add(-poolHomeOfflineGrace), Valid: true},
		OfflineBefore:     pgtype.Timestamptz{Time: now.Add(-poolOfflineGrace), Valid: true},
		BusyBefore:        pgtype.Timestamptz{Time: now.Add(-poolBusyWait), Valid: true},
		RowLimit:          int32(limit),
	})
	if err != nil {
		return 0, fmt.Errorf("list rebalance candidates: %w", err)
	}
	// A full page means more candidates may follow: resume after it next
	// round. A short page reached the end: start over next round.
	if len(rows) == limit {
		s.poolRebalance.set(rows[len(rows)-1].TaskID)
	} else {
		s.poolRebalance.set(pgtype.UUID{})
	}

	moved := 0
	var errs []error
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		placement := storedPlacement(r.Placement, r.CreatedAt.Time)
		if r.StillEligible && placement.StrandedAt != nil {
			// A machine can run it again: it is no longer stranded.
			if _, err := s.Queries.ClearPooledTaskStranded(ctx, r.TaskID); err != nil {
				slog.Warn("clear pooled task stranded marker failed", "task_id", util.UUIDToString(r.TaskID), "error", err)
			}
		}
		c := RebalanceCandidate{
			TaskID:                    r.TaskID,
			AgentID:                   r.AgentID,
			RuntimeID:                 r.RuntimeID,
			DaemonID:                  r.DaemonID,
			Status:                    r.Status,
			RuntimePoolRole:           r.RuntimePoolRole,
			Placement:                 placement,
			QueuedSince:               placement.PlacedAt,
			RuntimeOnline:             r.RuntimeOnline,
			RuntimeLastSeen:           r.RuntimeLastSeen.Time,
			StillEligible:             r.StillEligible,
			FullForAgent:              r.FullForAgent,
			FreeTeamCapacityElsewhere: r.FreeTeamCapacityElsewhere,
		}
		move, reason, exclude := rebalanceAction(c, now)
		if !move {
			continue
		}
		m := pooledMove{
			TaskID:         r.TaskID,
			AgentID:        r.AgentID,
			RuntimeID:      r.RuntimeID,
			IssueID:        r.IssueID,
			ChatSessionID:  r.ChatSessionID,
			DocID:          r.DocID,
			PoolOriginator: placementPoolOriginator(r.Placement),
			Exclude:        exclude,
			FreshSession:   true,
			Reason:         reason,
			// Re-parking only helps a task whose current runtime can never run it.
			AllowPark: reason == rebalanceReasonIneligible,
			// A busy move must land on a machine with a free slot, or not at all.
			RequireFreeSlot: reason == rebalanceReasonBusy,
		}
		if exclude && r.DaemonID != "" {
			m.ExcludeDaemonIDs = []string{r.DaemonID}
		}
		to, err := s.movePooledQueuedTask(ctx, m, now)
		if errors.Is(err, errPoolMoveNowhere) {
			if reason == rebalanceReasonIneligible {
				if err := s.strandPooledTask(ctx, r.TaskID, r.RuntimeID, placement, now); err != nil {
					slog.Warn("pooled task strand handling failed", "task_id", util.UUIDToString(r.TaskID), "error", err)
					errs = append(errs, err)
				}
			}
			continue
		}
		if err != nil {
			slog.Warn("pooled task rebalance failed", "task_id", util.UUIDToString(r.TaskID), "reason", reason, "error", err)
			errs = append(errs, err)
			continue
		}
		if to.Valid {
			moved++
		}
	}
	return moved, errors.Join(errs...)
}

// strandPooledTask handles an ineligible pending pooled task that no machine
// can take: the first time it records placement.stranded_at; once it has been
// stranded for poolStrandedFailAfter it fails the task with
// agent_pool_no_machine instead of leaving it to wait forever. The failure
// re-checks, under the row lock, that the task is still pending on the same
// runtime and still ineligible, so a claim, a move or a machine joining the
// pool in the meantime wins.
func (s *TaskService) strandPooledTask(ctx context.Context, taskID, runtimeID pgtype.UUID, placement TaskPlacement, now time.Time) error {
	if placement.StrandedAt == nil {
		_, err := s.Queries.MarkPooledTaskStranded(ctx, db.MarkPooledTaskStrandedParams{
			ID:         taskID,
			RuntimeID:  runtimeID,
			StrandedAt: pgtype.Timestamptz{Time: now.UTC(), Valid: true},
		})
		if err != nil {
			return fmt.Errorf("mark stranded: %w", err)
		}
		return nil
	}
	if now.Sub(*placement.StrandedAt) < poolStrandedFailAfter {
		return nil
	}
	failed, err := s.terminateTasksInTx(ctx, func(qtx *db.Queries) ([]db.AgentTaskQueue, error) {
		return qtx.FailStrandedPooledTask(ctx, db.FailStrandedPooledTaskParams{
			ID:             taskID,
			RuntimeID:      runtimeID,
			Error:          poolStrandedError,
			StrandedBefore: pgtype.Timestamptz{Time: now.Add(-poolStrandedFailAfter), Valid: true},
		})
	})
	if err != nil {
		return fmt.Errorf("fail stranded task: %w", err)
	}
	if len(failed) > 0 {
		slog.Info("pooled task failed: no machine in the pool can run it",
			"task_id", util.UUIDToString(taskID), "runtime_id", util.UUIDToString(runtimeID),
			"stranded_at", placement.StrandedAt)
		s.HandleFailedTasks(ctx, failed)
	}
	return nil
}

// Move reasons RelocatePooledQueuedTasks callers stamp on placement.move_reason.
const (
	// PoolMoveReasonLeftPool: the runtime's pool role narrowed.
	PoolMoveReasonLeftPool = "runtime_left_pool"
	// PoolMoveReasonRuntimeDeleted: the runtime is being deleted.
	PoolMoveReasonRuntimeDeleted = "runtime_deleted"
	// PoolMoveReasonToolChanged: the pooled agent's tool changed.
	PoolMoveReasonToolChanged = "agent_tool_changed"
	// PoolMoveReasonOriginatorChanged: a merge re-attributed the queued run
	// to another human, so its pool originator changed.
	PoolMoveReasonOriginatorChanged = "pool_originator_changed"
)

// RelocatePooledQueuedTasks moves every queued pooled task on runtimeIDs to
// another machine, excluding the machines behind all of those runtimes, and
// records reason on each move. A task no other machine can take stays where it
// is; the caller decides what happens to it next. Run it outside the caller's
// own transaction: each move takes the agent lock in its own transaction.
func (s *TaskService) RelocatePooledQueuedTasks(ctx context.Context, runtimeIDs []pgtype.UUID, reason string) (moved int, err error) {
	return s.relocatePooledQueuedTasks(ctx, runtimeIDs, reason, false)
}

// RelocateIneligiblePooledQueuedTasks is RelocatePooledQueuedTasks limited to
// the queued pooled tasks their runtime can no longer run, judged by
// pool_runtime_eligible against each task's own pool originator. It is the
// pool-role narrowing and tool-change path: a machine that goes team ->
// personal still accepts its owner's own runs, and those must stay where they
// are. It does not exclude any machine: placement only offers eligible
// runtimes, so a task may move to another runtime on its current machine.
func (s *TaskService) RelocateIneligiblePooledQueuedTasks(ctx context.Context, runtimeIDs []pgtype.UUID, reason string) (moved int, err error) {
	return s.relocatePooledQueuedTasks(ctx, runtimeIDs, reason, true)
}

// RelocateReattributedPooledTask follows a merge that re-attributed task (and
// with it the task's pool originator): when the task's runtime can no longer
// run it for its new pool originator, it is re-placed. Call it after the merge
// has committed and outside any transaction. It returns the task as it now
// stands (re-read when it moved). Failures are logged; the rebalancer is the
// backstop. A bound agent's task (no placement) is returned unchanged.
func (s *TaskService) RelocateReattributedPooledTask(ctx context.Context, task db.AgentTaskQueue) db.AgentTaskQueue {
	if len(task.Placement) == 0 || !task.RuntimeID.Valid || s.TxStarter == nil {
		return task
	}
	moved, err := s.RelocateIneligiblePooledQueuedTasks(ctx, []pgtype.UUID{task.RuntimeID}, PoolMoveReasonOriginatorChanged)
	if err != nil {
		slog.Warn("relocate re-attributed pooled task failed", "task_id", util.UUIDToString(task.ID), "error", err)
	}
	if moved == 0 {
		return task
	}
	fresh, err := s.Queries.GetAgentTask(ctx, task.ID)
	if err != nil {
		return task
	}
	return fresh
}

func (s *TaskService) relocatePooledQueuedTasks(ctx context.Context, runtimeIDs []pgtype.UUID, reason string, onlyIneligible bool) (moved int, err error) {
	if s.TxStarter == nil {
		return 0, errPoolRebalanceNoTx
	}
	if len(runtimeIDs) == 0 {
		return 0, nil
	}
	var daemonIDs []string
	if !onlyIneligible {
		daemonIDs, err = s.Queries.ListRuntimeDaemonIDs(ctx, runtimeIDs)
		if err != nil {
			return 0, fmt.Errorf("list relocated machines: %w", err)
		}
	}
	rows, err := s.Queries.ListPooledQueuedTasksOnRuntimes(ctx, db.ListPooledQueuedTasksOnRuntimesParams{
		RuntimeIds:     runtimeIDs,
		OnlyIneligible: onlyIneligible,
	})
	if err != nil {
		return 0, fmt.Errorf("list queued pooled tasks: %w", err)
	}
	now := time.Now()
	var errs []error
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		to, err := s.movePooledQueuedTask(ctx, pooledMove{
			TaskID:           r.TaskID,
			AgentID:          r.AgentID,
			RuntimeID:        r.RuntimeID,
			IssueID:          r.IssueID,
			ChatSessionID:    r.ChatSessionID,
			DocID:            r.DocID,
			PoolOriginator:   placementPoolOriginator(r.Placement),
			Exclude:          !onlyIneligible,
			ExcludeDaemonIDs: daemonIDs,
			FreshSession:     true,
			Reason:           reason,
			// The runtime is leaving: parking elsewhere beats staying.
			AllowPark: true,
		}, now)
		if errors.Is(err, errPoolMoveNowhere) {
			// Stays where it is; the caller decides what happens next.
			continue
		}
		if err != nil {
			slog.Warn("pooled task relocation failed", "task_id", util.UUIDToString(r.TaskID), "reason", reason, "error", err)
			errs = append(errs, err)
			continue
		}
		if to.Valid {
			moved++
		}
	}
	return moved, errors.Join(errs...)
}
