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
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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
}

// PlacementScope identifies the conversation a pooled task belongs to.
type PlacementScope struct {
	IssueID, ChatSessionID, DocID, OriginatorUserID pgtype.UUID
	FreshSession                                    bool
	ExcludeDaemonIDs                                []string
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
	HasLocalDirectory  bool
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
}

type PlacementDecision struct {
	RuntimeID pgtype.UUID
	Rule      PlacementRule
}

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
	// 2. Issue machine, only with free capacity.
	if in.IssueDaemonID != "" {
		for _, c := range cands {
			if c.DaemonID == in.IssueDaemonID && c.Online && c.MachineActive < c.MachineCapacity {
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
	// 4. Least-loaded online team machine.
	var best *PoolCandidate
	for i := range cands {
		c := &cands[i]
		if c.PoolRole != "team" || !c.Online {
			continue
		}
		if best == nil || loadLess(*c, *best) {
			best = c
		}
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
		RuntimeID:         r.RuntimeID,
		OwnerID:           r.OwnerID,
		DaemonID:          r.DaemonID.String,
		PoolRole:          r.PoolRole,
		Online:            r.Online,
		LastSeenAt:        r.LastSeenAt.Time,
		MachineActive:     int(r.MachineActive),
		MachineQueued:     int(r.MachineQueued),
		MachineCapacity:   int(r.MachineCapacity),
		HasLocalDirectory: hasLocalDir,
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
	return d.RuntimeID, &d, nil
}

// RecordPlacement stores the placement decision on the task. No-op for nil.
func (s *TaskService) RecordPlacement(ctx context.Context, q *db.Queries, taskID pgtype.UUID, d *PlacementDecision) error {
	if d == nil {
		return nil
	}
	payload, err := json.Marshal(TaskPlacement{Rule: d.Rule, PlacedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	return q.SetTaskPlacement(ctx, db.SetTaskPlacementParams{ID: taskID, Placement: payload})
}
