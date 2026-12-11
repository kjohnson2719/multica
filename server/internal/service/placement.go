package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// PlacementRule names the step of the placement order that chose a runtime.
type PlacementRule string

const (
	PlacementHomeRuntime  PlacementRule = "home_runtime"
	PlacementIssueMachine PlacementRule = "issue_machine"
	PlacementPersonal     PlacementRule = "personal"
	PlacementTeam         PlacementRule = "team"
	PlacementParked       PlacementRule = "parked"
)

// TaskPlacement is stored in agent_task_queue.placement.
type TaskPlacement struct {
	Rule       PlacementRule `json:"rule"`
	PlacedAt   time.Time     `json:"placed_at"`
	MovedFrom  string        `json:"moved_from,omitempty"`
	MoveReason string        `json:"move_reason,omitempty"`
	// PoolOriginator is the user whose personal machine this task may use (see
	// PoolOriginator); empty means team servers only.
	PoolOriginator string `json:"pool_originator,omitempty"`
	// StrandedAt is when the rebalancer first found the task ineligible on its
	// runtime with no machine able to take it; it fails after
	// poolStrandedFailAfter. Cleared by any move or once eligible again.
	StrandedAt *time.Time `json:"stranded_at,omitempty"`
}

// PlacementScope identifies the conversation a pooled task belongs to.
type PlacementScope struct {
	IssueID, ChatSessionID, DocID, OriginatorUserID pgtype.UUID
	FreshSession                                    bool
	ExcludeDaemonIDs                                []string
	// RequireFreeSlot restricts placement to online team machines with a free
	// slot (the rebalancer's busy move); see PlacementInput.RequireFreeSlot.
	RequireFreeSlot bool
}

// PoolCandidate is one eligible runtime with its machine-level load.
type PoolCandidate struct {
	RuntimeID, OwnerID pgtype.UUID
	DaemonID, PoolRole string
	Online             bool
	LastSeenAt         time.Time
	MachineActive      int
	MachineQueued      int
	MachineCapacity    int
	// AgentMachineActive is the agent's own active tasks on this machine
	// (CountAgentActiveTasksOnMachine), checked against the agent's
	// max_concurrent_tasks the way a claim checks it.
	AgentMachineActive int
	// RuntimeActive / RuntimeCapacity are this runtime's active tasks and its
	// own max_concurrent_tasks (0 = no runtime cap).
	RuntimeActive     int
	RuntimeCapacity   int
	HasLocalDirectory bool
}

// fullForAgent reports whether a claim on c would refuse another of this
// agent's tasks right now: the machine is at capacity, the agent is at its
// per-machine cap there, or the runtime is at its own cap. agentCapacity 0
// means no agent cap is known.
func (c PoolCandidate) fullForAgent(agentCapacity int) bool {
	if c.MachineActive >= c.MachineCapacity {
		return true
	}
	if agentCapacity > 0 && c.AgentMachineActive >= agentCapacity {
		return true
	}
	return c.RuntimeCapacity > 0 && c.RuntimeActive >= c.RuntimeCapacity
}

// PlacementInput is everything choosePlacement needs; it does no I/O.
type PlacementInput struct {
	Candidates            []PoolCandidate
	HomeRuntimeID         pgtype.UUID
	IssueDaemonID         string
	OriginatorUserID      pgtype.UUID
	RequireLocalDirectory bool
	FreshSession          bool
	ExcludeDaemonIDs      []string
	// AgentCapacity is the agent's max_concurrent_tasks, which caps a pooled
	// agent per machine (0 = unknown, no cap applied).
	AgentCapacity int
	// RequireFreeSlot keeps only online team machines that are not full for
	// this agent (see PoolCandidate.fullForAgent). A busy move uses it so the
	// task never lands on another full machine (or on a personal machine,
	// which may be busy); with no such machine, placement fails with
	// ErrNoPoolMachine and the task stays.
	RequireFreeSlot bool
}

type PlacementDecision struct {
	RuntimeID pgtype.UUID
	Rule      PlacementRule
	// PoolOriginator is the scope's originator, recorded with the placement.
	PoolOriginator pgtype.UUID
}

// PoolOriginator is the human whose personal pool machine may run a task with
// this attribution: the attributed user when the run is their own direct
// action (direct_human and HumanAction), and nobody otherwise. Schedules,
// webhooks, agent delegation and the issue-creator fallback resolve a human for
// authority and accountability, but nobody started the run, so it goes to team
// servers only.
func PoolOriginator(attr attribution.Result) pgtype.UUID {
	if attr.Source != attribution.SourceDirectHuman || !attr.HumanAction {
		return pgtype.UUID{}
	}
	return attr.UserID
}

// placementPoolOriginator reads the pool originator recorded on a task's
// placement. A task without one (bound, or placed before it was recorded)
// has none.
func placementPoolOriginator(raw []byte) pgtype.UUID {
	if len(raw) == 0 {
		return pgtype.UUID{}
	}
	var p TaskPlacement
	if err := json.Unmarshal(raw, &p); err != nil || p.PoolOriginator == "" {
		return pgtype.UUID{}
	}
	id, err := util.ParseUUID(p.PoolOriginator)
	if err != nil {
		return pgtype.UUID{}
	}
	return id
}

// TaskPoolOriginator is the pool originator recorded on task's placement:
// the only user whose personal pool machine may run it. Invalid means team
// servers only.
func TaskPoolOriginator(task db.AgentTaskQueue) pgtype.UUID {
	return placementPoolOriginator(task.Placement)
}

// PooledTaskRuntimeEligible reports whether task's stamped runtime may still
// run it for pooled agentID, judged against the task's own pool originator.
// It is a plain read (pool_runtime_eligible is STABLE and takes no locks).
func PooledTaskRuntimeEligible(ctx context.Context, q *db.Queries, agentID pgtype.UUID, task db.AgentTaskQueue) (bool, error) {
	return q.IsPoolRuntimeEligible(ctx, db.IsPoolRuntimeEligibleParams{
		AgentID:          agentID,
		RuntimeID:        task.RuntimeID,
		OriginatorUserID: TaskPoolOriginator(task),
	})
}

// ReasonAgentPoolNoMachine is the readiness reason for a pooled agent with no
// eligible machine.
const ReasonAgentPoolNoMachine = dispatch.ReasonAgentPoolNoMachine

var (
	ErrNoPoolMachine           = errors.New("no machine in the pool can run this agent's tool")
	ErrNoLocalDirectoryMachine = errors.New("no machine in the pool has this project's local directory")
)

// AgentHasExecutionTarget reports whether an agent can run tasks at all: it is
// either bound to a runtime or pooled.
func AgentHasExecutionTarget(agent db.Agent) bool {
	return agent.RuntimeID.Valid || agent.PlacementMode == "pooled"
}

// loadLess reports whether a is strictly less loaded than b, comparing
// (active+queued)/capacity without floating point.
func loadLess(a, b PoolCandidate) bool {
	ac, bc := max(a.MachineCapacity, 1), max(b.MachineCapacity, 1)
	l, r := (a.MachineActive+a.MachineQueued)*bc, (b.MachineActive+b.MachineQueued)*ac
	if l != r {
		return l < r
	}
	if a.MachineQueued != b.MachineQueued {
		return a.MachineQueued < b.MachineQueued
	}
	return uuidString(a.RuntimeID) < uuidString(b.RuntimeID)
}

// choosePlacement picks the runtime for a pooled task. Order: home runtime,
// issue machine, originator's personal machine, least-loaded team machine,
// then parking on the most recently seen usable machine.
func choosePlacement(in PlacementInput) (PlacementDecision, error) {
	excluded := make(map[string]bool, len(in.ExcludeDaemonIDs))
	for _, d := range in.ExcludeDaemonIDs {
		excluded[d] = true
	}
	// A candidate is usable when its role permits this originator. The SQL
	// already guarantees this; it is re-checked so the pure function can never
	// hand out someone else's personal machine.
	var cands []PoolCandidate
	for _, c := range in.Candidates {
		if excluded[c.DaemonID] {
			continue
		}
		if in.RequireFreeSlot && (c.PoolRole != "team" || !c.Online || c.fullForAgent(in.AgentCapacity)) {
			continue
		}
		switch {
		case c.PoolRole == "team":
		case c.PoolRole == "personal" && in.OriginatorUserID.Valid && c.OwnerID == in.OriginatorUserID:
		default:
			continue
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return PlacementDecision{}, ErrNoPoolMachine
	}
	if in.RequireLocalDirectory {
		kept := cands[:0:0]
		for _, c := range cands {
			if c.HasLocalDirectory {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			return PlacementDecision{}, ErrNoLocalDirectoryMachine
		}
		cands = kept
	}

	// 1. Home runtime, even when busy or offline (the rebalancer moves a home
	// placement only after it has been offline long enough).
	if !in.FreshSession && in.HomeRuntimeID.Valid {
		for _, c := range cands {
			if c.RuntimeID == in.HomeRuntimeID {
				return PlacementDecision{RuntimeID: c.RuntimeID, Rule: PlacementHomeRuntime}, nil
			}
		}
	}
	// 2. Issue machine, only with a free slot: its active plus queued tasks
	// below capacity, and not full for this agent.
	if in.IssueDaemonID != "" {
		for _, c := range cands {
			if c.DaemonID == in.IssueDaemonID && c.Online &&
				c.MachineActive+c.MachineQueued < c.MachineCapacity && !c.fullForAgent(in.AgentCapacity) {
				return PlacementDecision{RuntimeID: c.RuntimeID, Rule: PlacementIssueMachine}, nil
			}
		}
	}
	// 3. The originator's own machine, even when busy.
	for _, c := range cands {
		if c.PoolRole == "personal" && c.Online && c.OwnerID == in.OriginatorUserID {
			return PlacementDecision{RuntimeID: c.RuntimeID, Rule: PlacementPersonal}, nil
		}
	}
	// 4. Least-loaded online team machine, preferring machines that are not
	// full for this agent (a claim there would refuse the task); when every
	// one is full, the least-loaded of them.
	var best, bestFree *PoolCandidate
	for i := range cands {
		c := &cands[i]
		if c.PoolRole != "team" || !c.Online {
			continue
		}
		if best == nil || loadLess(*c, *best) {
			best = c
		}
		if !c.fullForAgent(in.AgentCapacity) && (bestFree == nil || loadLess(*c, *bestFree)) {
			bestFree = c
		}
	}
	if bestFree != nil {
		best = bestFree
	}
	if best != nil {
		return PlacementDecision{RuntimeID: best.RuntimeID, Rule: PlacementTeam}, nil
	}
	// 5. Nothing online: park on the most recently seen machine.
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].LastSeenAt.After(cands[j].LastSeenAt) })
	return PlacementDecision{RuntimeID: cands[0].RuntimeID, Rule: PlacementParked}, nil
}

// placePooledTask loads candidates and scope facts, then runs choosePlacement.
func (s *TaskService) placePooledTask(ctx context.Context, q *db.Queries, agent db.Agent, scope PlacementScope) (PlacementDecision, error) {
	rows, err := q.ListPoolCandidateRuntimes(ctx, db.ListPoolCandidateRuntimesParams{
		AgentID:          agent.ID,
		OriginatorUserID: scope.OriginatorUserID,
	})
	if err != nil {
		return PlacementDecision{}, fmt.Errorf("list pool candidates: %w", err)
	}

	in := PlacementInput{
		OriginatorUserID: scope.OriginatorUserID,
		FreshSession:     scope.FreshSession,
		ExcludeDaemonIDs: scope.ExcludeDaemonIDs,
		RequireFreeSlot:  scope.RequireFreeSlot,
		AgentCapacity:    int(agent.MaxConcurrentTasks),
	}

	if scope.IssueID.Valid {
		daemonIDs, err := q.ListIssueProjectLocalDirectoryDaemonIDs(ctx, scope.IssueID)
		if err != nil {
			return PlacementDecision{}, fmt.Errorf("list project local directories: %w", err)
		}
		hasDir := make(map[string]bool, len(daemonIDs))
		for _, d := range daemonIDs {
			hasDir[d] = true
		}
		in.RequireLocalDirectory = len(hasDir) > 0
		for _, r := range rows {
			in.Candidates = append(in.Candidates, poolCandidateFromRow(r, hasDir[r.DaemonID.String]))
		}
		daemonID, err := q.GetIssueLatestDaemonID(ctx, scope.IssueID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return PlacementDecision{}, fmt.Errorf("get issue daemon: %w", err)
		}
		in.IssueDaemonID = daemonID
	} else {
		for _, r := range rows {
			in.Candidates = append(in.Candidates, poolCandidateFromRow(r, false))
		}
	}

	if !scope.FreshSession {
		home, err := q.GetAgentHomeRuntime(ctx, db.GetAgentHomeRuntimeParams{
			AgentID:       agent.ID,
			IssueID:       scope.IssueID,
			ChatSessionID: scope.ChatSessionID,
			DocID:         scope.DocID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return PlacementDecision{}, fmt.Errorf("get home runtime: %w", err)
		}
		in.HomeRuntimeID = home
	}

	return choosePlacement(in)
}

func poolCandidateFromRow(r db.ListPoolCandidateRuntimesRow, hasLocalDir bool) PoolCandidate {
	return PoolCandidate{
		RuntimeID:          r.RuntimeID,
		OwnerID:            r.OwnerID,
		DaemonID:           r.DaemonID.String,
		PoolRole:           r.PoolRole,
		Online:             r.Online,
		LastSeenAt:         r.LastSeenAt.Time,
		MachineActive:      int(r.MachineActive),
		MachineQueued:      int(r.MachineQueued),
		MachineCapacity:    int(r.MachineCapacity),
		AgentMachineActive: int(r.AgentMachineActive),
		RuntimeActive:      int(r.RuntimeActive),
		RuntimeCapacity:    int(r.RuntimeCapacity),
		HasLocalDirectory:  hasLocalDir,
	}
}

// ResolveEnqueueRuntime returns the runtime a new task for agent should be
// queued on. A bound agent returns its own runtime and a nil decision; a pooled
// agent is placed and the decision should be persisted with RecordPlacement.
func (s *TaskService) ResolveEnqueueRuntime(ctx context.Context, q *db.Queries, agent db.Agent, scope PlacementScope) (pgtype.UUID, *PlacementDecision, error) {
	if agent.PlacementMode != "pooled" {
		return agent.RuntimeID, nil, nil
	}
	d, err := s.placePooledTask(ctx, q, agent, scope)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	d.PoolOriginator = scope.OriginatorUserID
	return d.RuntimeID, &d, nil
}

// insertPlacedTask places a new task for agent, inserts it on the chosen
// runtime, and records the placement on the same queries handle. Pass the
// insert's transaction so the placement commits with the row. Insert errors
// are returned unwrapped so callers keep their duplicate/no-row handling.
func (s *TaskService) insertPlacedTask(ctx context.Context, q *db.Queries, agent db.Agent, scope PlacementScope, insert func(runtimeID pgtype.UUID) (db.AgentTaskQueue, error)) (db.AgentTaskQueue, error) {
	runtimeID, decision, err := s.ResolveEnqueueRuntime(ctx, q, agent, scope)
	if err != nil {
		return db.AgentTaskQueue{}, fmt.Errorf("place task: %w", err)
	}
	task, err := insert(runtimeID)
	if err != nil {
		return task, err
	}
	if err := s.RecordPlacement(ctx, q, task.ID, decision); err != nil {
		return db.AgentTaskQueue{}, fmt.Errorf("record placement: %w", err)
	}
	return task, nil
}

// runEnqueueTx runs fn in a transaction when agent is pooled, so a placement
// commits with its insert. A bound agent keeps the caller's single-statement
// path on s.Queries.
func (s *TaskService) runEnqueueTx(ctx context.Context, agent db.Agent, fn func(*db.Queries) error) error {
	if agent.PlacementMode != "pooled" {
		return fn(s.Queries)
	}
	return s.runInTx(ctx, fn)
}

// placeRetryTask resolves the runtime for a retry of parent. A retry continues
// the parent's conversation, so it is placed with the parent's scope. When the
// parent failed because its runtime went offline, or its runtime is offline
// now, that machine is excluded and
// the retry starts a fresh session; if no other machine can take it, it waits
// on the parent's machine as a bound agent's retry would. A bound agent gets an
// invalid runtime, so CreateRetryTask keeps its existing runtime choice.
func (s *TaskService) placeRetryTask(ctx context.Context, q *db.Queries, parent db.AgentTaskQueue, failureReason string) (pgtype.UUID, *PlacementDecision, error) {
	agent, err := q.GetAgent(ctx, parent.AgentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil, nil
	}
	if err != nil {
		return pgtype.UUID{}, nil, fmt.Errorf("load retry agent: %w", err)
	}
	if agent.PlacementMode != "pooled" {
		return pgtype.UUID{}, nil, nil
	}
	scope := PlacementScope{
		IssueID:          parent.IssueID,
		ChatSessionID:    parent.ChatSessionID,
		DocID:            parent.DocID,
		OriginatorUserID: placementPoolOriginator(parent.Placement),
		FreshSession:     failureReason == "codex_semantic_inactivity",
	}
	if parent.RuntimeID.Valid {
		rt, err := q.GetAgentRuntime(ctx, parent.RuntimeID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, nil, fmt.Errorf("load retry parent runtime: %w", err)
		}
		// Leave the parent's machine when the parent failed because it went
		// offline, or (lacking that signal) when it is offline right now: the
		// home-runtime rule would otherwise pin the retry to a dead machine.
		offline := failureReason == string(taskfailure.ReasonRuntimeOffline) || (err == nil && rt.Status != "online")
		if err == nil && offline && rt.DaemonID.Valid {
			moved := scope
			moved.FreshSession = true
			moved.ExcludeDaemonIDs = []string{rt.DaemonID.String}
			runtimeID, d, err := s.ResolveEnqueueRuntime(ctx, q, agent, moved)
			if !errors.Is(err, ErrNoPoolMachine) && !errors.Is(err, ErrNoLocalDirectoryMachine) {
				return runtimeID, d, err
			}
		}
	}
	return s.ResolveEnqueueRuntime(ctx, q, agent, scope)
}

// ReasonAgentPoolNoLocalDirectoryMachine is the readiness reason for a pooled
// agent whose issue's project directory is on no machine in the pool.
const ReasonAgentPoolNoLocalDirectoryMachine = dispatch.ReasonAgentPoolNoLocalDirectoryMachine

// PoolPlacementReason maps a pool placement refusal to its dispatch reason
// code (ErrNoPoolMachine -> agent_pool_no_machine, ErrNoLocalDirectoryMachine
// -> agent_pool_no_local_directory_machine).
func PoolPlacementReason(err error) (dispatch.ReasonCode, bool) {
	switch {
	case errors.Is(err, ErrNoLocalDirectoryMachine):
		return ReasonAgentPoolNoLocalDirectoryMachine, true
	case errors.Is(err, ErrNoPoolMachine):
		return ReasonAgentPoolNoMachine, true
	default:
		return "", false
	}
}

// isPlacementErr reports whether err is a pool placement refusal.
func isPlacementErr(err error) bool {
	return errors.Is(err, ErrNoPoolMachine) || errors.Is(err, ErrNoLocalDirectoryMachine)
}

// RecordPlacement stores the placement decision on the task. No-op for nil.
func (s *TaskService) RecordPlacement(ctx context.Context, q *db.Queries, taskID pgtype.UUID, d *PlacementDecision) error {
	if d == nil {
		return nil
	}
	placement := TaskPlacement{Rule: d.Rule, PlacedAt: time.Now().UTC()}
	if d.PoolOriginator.Valid {
		placement.PoolOriginator = util.UUIDToString(d.PoolOriginator)
	}
	payload, err := json.Marshal(placement)
	if err != nil {
		return err
	}
	return q.SetTaskPlacement(ctx, db.SetTaskPlacementParams{ID: taskID, Placement: payload})
}
