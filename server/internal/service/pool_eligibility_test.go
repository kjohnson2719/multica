package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var poolEligSeq atomic.Int64

func TestPoolRuntimeEligible(t *testing.T) {
	pool := sharedTestPool(t)
	q := db.New(pool)

	n := poolEligSeq.Add(1)
	fx := testutil.New(pool, "", "")
	ownerID := fx.User(t, "pool owner", fmt.Sprintf("pool-owner-%d@multica.test", n))
	otherID := fx.User(t, "pool other", fmt.Sprintf("pool-other-%d@multica.test", n))
	wsID := fx.Workspace(t, "pool ws", fmt.Sprintf("pool-ws-%d", n))
	otherWsID := fx.Workspace(t, "pool ws2", fmt.Sprintf("pool-ws2-%d", n))
	fx.Member(t, wsID, ownerID, "owner")
	fx.WorkspaceID = wsID
	fx.UserID = ownerID

	// profile_id is a plain UUID (no foreign key), so no runtime_profile row is needed.
	profileID := uuid.NewString()

	// rt builds a local runtime on a daemon; overrides adjust the column under test.
	seq := 0
	rt := func(over testutil.Cols) string {
		seq++
		cols := testutil.Cols{
			"daemon_id":    fmt.Sprintf("pool-daemon-%d-%d", n, seq),
			"runtime_mode": "local",
			"provider":     "claude",
			"pool_role":    "team",
		}
		for k, v := range over {
			cols[k] = v
		}
		return fx.Runtime(t, fmt.Sprintf("pool-rt-%d-%d", n, seq), cols)
	}

	// The agents need *some* runtime_id (still NOT NULL on agent); a plain
	// non-pool cloud runtime serves.
	anchor := fx.Runtime(t, fmt.Sprintf("pool-anchor-%d", n))
	pooledAgent := fx.Agent(t, "pooled", anchor, testutil.Cols{"placement_mode": "pooled", "pool_provider": "claude"})
	boundAgent := fx.Agent(t, "bound", anchor)
	profileAgent := fx.Agent(t, "profiled", anchor, testutil.Cols{"placement_mode": "pooled", "pool_runtime_profile_id": profileID})

	cases := []struct {
		name       string
		agent      string
		runtime    string
		originator string
		want       bool
	}{
		{"bound agent", boundAgent, rt(nil), "", false},
		{"pooled provider match team", pooledAgent, rt(nil), "", true},
		{"provider mismatch", pooledAgent, rt(testutil.Cols{"provider": "codex"}), "", false},
		{"personal owner is originator", pooledAgent, rt(testutil.Cols{"pool_role": "personal", "owner_id": ownerID}), ownerID, true},
		{"personal owner is not originator", pooledAgent, rt(testutil.Cols{"pool_role": "personal", "owner_id": ownerID}), otherID, false},
		{"personal no originator", pooledAgent, rt(testutil.Cols{"pool_role": "personal", "owner_id": ownerID}), "", false},
		{"pool_role none", pooledAgent, rt(testutil.Cols{"pool_role": "none"}), "", false},
		{"no daemon", pooledAgent, rt(testutil.Cols{"daemon_id": nil}), "", false},
		{"cloud runtime", pooledAgent, rt(testutil.Cols{"runtime_mode": "cloud"}), "", false},
		{"profile agent, same profile", profileAgent, rt(testutil.Cols{"profile_id": profileID}), "", true},
		{"profile agent, plain runtime same provider", profileAgent, rt(testutil.Cols{"provider": "claude"}), "", false},
		{"runtime in another workspace", pooledAgent, rt(testutil.Cols{"workspace_id": otherWsID}), "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var orig pgtype.UUID
			if tc.originator != "" {
				orig = util.MustParseUUID(tc.originator)
			}
			got, err := q.IsPoolRuntimeEligible(context.Background(), db.IsPoolRuntimeEligibleParams{
				AgentID:          util.MustParseUUID(tc.agent),
				RuntimeID:        util.MustParseUUID(tc.runtime),
				OriginatorUserID: orig,
			})
			if err != nil {
				t.Fatalf("IsPoolRuntimeEligible: %v", err)
			}
			if got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}
