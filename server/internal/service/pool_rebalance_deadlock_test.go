package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// waitForPoolWaiterBlockedBy returns the backend pid of a session waiting on
// a row lock held by holderPID, or 0 after timeout. Same probe as the handler
// package's waitForWaiterPIDBlockedBy.
func waitForPoolWaiterBlockedBy(t *testing.T, pool *pgxpool.Pool, holderPID int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var pid int
		err := pool.QueryRow(context.Background(), `
			SELECT pid FROM pg_stat_activity
			WHERE datname = current_database()
			  AND state = 'active'
			  AND wait_event_type = 'Lock'
			  AND wait_event IN ('transactionid', 'tuple')
			  AND $1::int = ANY(pg_blocking_pids(pid))
			LIMIT 1
		`, holderPID).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("probe pg_stat_activity for waiters blocked by pid %d: %v", holderPID, err)
		}
		if time.Now().After(deadline) {
			return 0
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// A claim holds the agent row (FOR UPDATE, as claimTask does) while the
// rebalancer moves the same queued task. The rebalancer takes the agent lock
// first (MUL-9501 order: agent, then the task row), so it parks behind the
// claim instead of forming a cycle. Exactly one side wins: a committed claim
// leaves the task dispatched where it was (the move's CAS finds nothing), and
// a claim that rolls back lets the move through.
func TestRebalanceMoveVsClaimNoDeadlock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		commitClaim bool
	}{
		{"claim commits", true},
		{"claim rolls back", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newPlacementFixture(t)
			original := p.poolRuntime(t, "original server", "original")
			target := p.poolRuntime(t, "target server", "target")
			agentID := p.pooledAgent(t, "rebalance interleave agent")
			taskID := p.pooledTask(t, agentID, original, "", placementJSON(PlacementTeam, time.Now(), ""))

			claimTx, err := p.pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin claim tx: %v", err)
			}
			defer claimTx.Rollback(ctx)
			var claimPID int
			if err := claimTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&claimPID); err != nil {
				t.Fatalf("claim pid: %v", err)
			}
			claimQ := p.q.WithTx(claimTx)
			if _, err := claimQ.GetAgentForClaimUpdate(ctx, util.MustParseUUID(agentID)); err != nil {
				t.Fatalf("claim agent lock: %v", err)
			}

			type result struct {
				to  pgtype.UUID
				err error
			}
			done := make(chan result, 1)
			move := p.staleMove(t, taskID, agentID, original, "original")
			go func() {
				to, err := p.svc.movePooledQueuedTask(ctx, move, time.Now())
				done <- result{to, err}
			}()

			if waitForPoolWaiterBlockedBy(t, p.pool, claimPID, 5*time.Second) == 0 {
				select {
				case r := <-done:
					t.Fatalf("rebalancer did not wait for the claim's agent lock (finished with to=%s err=%v)", util.UUIDToString(r.to), r.err)
				default:
					t.Fatal("rebalancer is not blocked by the claim transaction")
				}
			}

			if tc.commitClaim {
				claimed, err := claimQ.ClaimAgentTask(ctx, db.ClaimAgentTaskParams{
					AgentID:          util.MustParseUUID(agentID),
					RuntimeID:        util.MustParseUUID(original),
					PrepareLeaseSecs: 60,
				})
				if err != nil {
					t.Fatalf("ClaimAgentTask: %v", err)
				}
				if util.UUIDToString(claimed.ID) != taskID {
					t.Fatalf("claimed %s, want %s", util.UUIDToString(claimed.ID), taskID)
				}
				if err := claimTx.Commit(ctx); err != nil {
					t.Fatalf("commit claim: %v", err)
				}
			} else if err := claimTx.Rollback(ctx); err != nil {
				t.Fatalf("roll back claim: %v", err)
			}

			var r result
			select {
			case r = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("rebalancer still blocked after the claim finished")
			}
			if isDeadlock(r.err) {
				t.Fatalf("deadlock between claim and rebalancer: %v", r.err)
			}
			if r.err != nil {
				t.Fatalf("movePooledQueuedTask: %v", r.err)
			}

			got := p.taskPlacement(t, taskID)
			if tc.commitClaim {
				if r.to.Valid {
					t.Fatalf("rebalancer moved a claimed task to %s", util.UUIDToString(r.to))
				}
				if got.status != "dispatched" || got.runtimeID != original {
					t.Fatalf("task is %s on %s, want dispatched on %s", got.status, got.runtimeID, original)
				}
				return
			}
			if util.UUIDToString(r.to) != target {
				t.Fatalf("rebalancer moved to %s, want %s", util.UUIDToString(r.to), target)
			}
			assertMoved(t, got, target, original, "busy")
		})
	}
}
