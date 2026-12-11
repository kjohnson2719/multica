package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
)

const (
	// poolRebalanceInterval paces the pooled-agent rebalancer. A stranded
	// queued task waits at most one interval past its grace before it moves.
	poolRebalanceInterval = 20 * time.Second
	// poolRebalanceBudget bounds the candidates one round considers.
	poolRebalanceBudget = 200
)

// pooledQueueRebalancer is the slice of TaskService this sweeper drives.
type pooledQueueRebalancer interface {
	RebalancePooledQueue(ctx context.Context, now time.Time, limit int) (int, error)
}

var _ pooledQueueRebalancer = (*service.TaskService)(nil)

// poolRebalancerReady reports whether the task service can run the
// rebalancer: each move locks the agent and updates the task in one
// transaction, so it needs a transaction starter.
func poolRebalancerReady(svc *service.TaskService) bool {
	return svc != nil && svc.TxStarter != nil
}

// runPoolRebalanceSweeper moves queued tasks of pooled agents off machines
// that went offline, left the pool, or are full while another has room. It
// runs on its own goroutine so a slow round never delays runtime liveness.
func runPoolRebalanceSweeper(ctx context.Context, r pooledQueueRebalancer) {
	runPeriodicSweep(ctx, poolRebalanceInterval, func() {
		sweepPooledQueue(ctx, r)
	})
}

func sweepPooledQueue(ctx context.Context, r pooledQueueRebalancer) {
	roundCtx, cancel := context.WithTimeout(ctx, poolRebalanceInterval)
	defer cancel()
	moved, err := r.RebalancePooledQueue(roundCtx, time.Now(), poolRebalanceBudget)
	if err != nil {
		slog.Warn("pooled task rebalance round failed", "moved", moved, "error", err)
		return
	}
	if moved > 0 {
		slog.Info("pooled task rebalance moved tasks", "count", moved)
	}
}
