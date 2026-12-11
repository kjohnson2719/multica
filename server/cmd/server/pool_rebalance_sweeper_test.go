package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
)

type fakePooledQueueRebalancer struct {
	calls    int
	limit    int
	deadline bool
	err      error
}

func (f *fakePooledQueueRebalancer) RebalancePooledQueue(ctx context.Context, _ time.Time, limit int) (int, error) {
	f.calls++
	f.limit = limit
	_, f.deadline = ctx.Deadline()
	return 0, f.err
}

func TestSweepPooledQueueUsesBudgetAndRoundDeadline(t *testing.T) {
	f := &fakePooledQueueRebalancer{}
	sweepPooledQueue(context.Background(), f)
	if f.calls != 1 || f.limit != poolRebalanceBudget || !f.deadline {
		t.Fatalf("calls=%d limit=%d deadline=%v, want 1/%d/true", f.calls, f.limit, f.deadline, poolRebalanceBudget)
	}
	// A failed round is logged, not fatal.
	f.err = errors.New("boom")
	sweepPooledQueue(context.Background(), f)
	if f.calls != 2 {
		t.Fatalf("calls=%d after a failed round, want 2", f.calls)
	}
}

func TestPoolRebalancerReadyNeedsTransactions(t *testing.T) {
	if poolRebalancerReady(nil) {
		t.Fatal("nil task service must not start the rebalancer")
	}
	if poolRebalancerReady(&service.TaskService{}) {
		t.Fatal("a task service without a TxStarter must not start the rebalancer")
	}
}
