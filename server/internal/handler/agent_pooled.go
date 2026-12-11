package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Agent placement modes (agent.placement_mode).
const (
	agentPlacementBound  = "bound"
	agentPlacementPooled = "pooled"
)

// agentPlacementModeOrBound reads a stored placement mode; anything but
// "pooled" is bound.
func agentPlacementModeOrBound(mode string) string {
	if mode == agentPlacementPooled {
		return agentPlacementPooled
	}
	return agentPlacementBound
}

// parseAgentPlacementMode validates a requested placement mode.
func parseAgentPlacementMode(mode string) (string, bool) {
	switch mode {
	case agentPlacementBound, agentPlacementPooled:
		return mode, true
	}
	return "", false
}

// poolTool is what a machine must have to run a pooled agent: a built-in
// provider or one custom runtime profile of the workspace, never both.
type poolTool struct {
	Provider  pgtype.Text
	ProfileID pgtype.UUID
	// ProviderName is the provider the tool runs (the profile's runtime type
	// for a profile), for provider-specific validation.
	ProviderName string
}

// storedPoolTool reads a pooled agent's current tool.
func (h *Handler) storedPoolTool(ctx context.Context, a db.Agent) (poolTool, error) {
	tool := poolTool{Provider: a.PoolProvider, ProfileID: a.PoolRuntimeProfileID}
	if a.PoolRuntimeProfileID.Valid {
		profile, err := h.Queries.GetRuntimeProfileForWorkspace(ctx, db.GetRuntimeProfileForWorkspaceParams{
			ID: a.PoolRuntimeProfileID, WorkspaceID: a.WorkspaceID,
		})
		if err != nil {
			return poolTool{}, err
		}
		tool.ProviderName = agent.ProfileRuntimeType(profile.RuntimeType, profile.ProtocolFamily)
		return tool, nil
	}
	tool.ProviderName = a.PoolProvider.String
	return tool, nil
}

// resolvePoolTool validates a requested pool tool: exactly one of a non-empty
// provider and a runtime profile of this workspace. It writes the 400 itself.
func (h *Handler) resolvePoolTool(ctx context.Context, w http.ResponseWriter, workspaceID pgtype.UUID, provider, profileID *string) (poolTool, bool) {
	hasProvider := provider != nil && *provider != ""
	hasProfile := profileID != nil && *profileID != ""
	if hasProvider == hasProfile {
		writeError(w, http.StatusBadRequest, "a pooled agent needs exactly one of pool_provider or pool_runtime_profile_id")
		return poolTool{}, false
	}
	if hasProvider {
		name := strings.TrimSpace(*provider)
		if name == "" {
			writeError(w, http.StatusBadRequest, "pool_provider must not be blank")
			return poolTool{}, false
		}
		// Only a built-in CLI a daemon can register on a machine (a protocol
		// family in SupportedTypes, or a built-in runtime identity such as
		// omp) can ever back a pool runtime. Cloud-only providers (qoder_cloud)
		// and unknown strings would leave the agent with no machine at all.
		if !agent.IsSupportedType(name) && !agent.IsBuiltinRuntime(name) {
			writeError(w, http.StatusBadRequest, "pool_provider must be a built-in local agent CLI")
			return poolTool{}, false
		}
		return poolTool{Provider: pgtype.Text{String: name, Valid: true}, ProviderName: name}, true
	}
	id, ok := parseUUIDOrBadRequest(w, *profileID, "pool_runtime_profile_id")
	if !ok {
		return poolTool{}, false
	}
	profile, err := h.Queries.GetRuntimeProfileForWorkspace(ctx, db.GetRuntimeProfileForWorkspaceParams{
		ID: id, WorkspaceID: workspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "invalid pool_runtime_profile_id")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to load runtime profile")
		}
		return poolTool{}, false
	}
	return poolTool{ProfileID: profile.ID, ProviderName: agent.ProfileRuntimeType(profile.RuntimeType, profile.ProtocolFamily)}, true
}

// agentPoolsEnabled reports whether switching an agent to pooled is allowed.
// Agents that are already pooled keep running and stay editable without it.
func (h *Handler) agentPoolsEnabled(ctx context.Context) bool {
	return featureflags.AgentPoolsV1Enabled(ctx, h.FeatureFlags)
}

const agentPoolsDisabledError = "pooled agents are not enabled for this workspace"

// loadPoolMachinesOnline counts, per pooled non-archived agent, the distinct
// machines with an online runtime that may run it for viewerID as the run's
// pool originator. A viewer that is not a user counts team machines only.
func (h *Handler) loadPoolMachinesOnline(ctx context.Context, agents []db.Agent, viewerID string) (map[pgtype.UUID]int, error) {
	ids := make([]pgtype.UUID, 0)
	for _, a := range agents {
		if a.PlacementMode == agentPlacementPooled && !a.ArchivedAt.Valid {
			ids = append(ids, a.ID)
		}
	}
	result := make(map[pgtype.UUID]int, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	viewer, err := util.ParseUUID(viewerID)
	if err != nil {
		viewer = pgtype.UUID{}
	}
	rows, err := h.Queries.CountPoolMachinesOnlineForAgents(ctx, db.CountPoolMachinesOnlineForAgentsParams{
		AgentIds: ids,
		ViewerID: viewer,
	})
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		result[id] = 0
	}
	for _, row := range rows {
		result[row.AgentID] = int(row.MachinesOnline)
	}
	return result, nil
}

// applyPoolPresence sets a pooled agent's machine count and its coarse
// availability: online exactly when some eligible machine is online. Bound and
// archived agents are left alone.
func applyPoolPresence(resp *AgentResponse, a db.Agent, counts map[pgtype.UUID]int) {
	n, ok := counts[a.ID]
	if !ok {
		return
	}
	resp.PoolMachinesOnline = n
	if n > 0 {
		resp.RuntimeAvailability = "online"
	} else {
		resp.RuntimeAvailability = "offline"
	}
}

// attachPoolPresence fills the pool fields of a single-agent response for the
// requesting user. Failure leaves them zero and is logged by the caller.
func (h *Handler) attachPoolPresence(ctx context.Context, resp *AgentResponse, a db.Agent, viewerID string) error {
	counts, err := h.loadPoolMachinesOnline(ctx, []db.Agent{a}, viewerID)
	if err != nil {
		return err
	}
	applyPoolPresence(resp, a, counts)
	return nil
}

// attachPoolPresenceLogged is attachPoolPresence for the requesting user on a
// mutation response, where a failed count must not fail the committed write:
// it is logged and the fields stay zero. Every handler that returns an
// AgentResponse to a user uses it (or attachPoolPresence / the batched
// applyPoolPresence); broadcasts never carry it (see broadcastAgentResponse).
func (h *Handler) attachPoolPresenceLogged(r *http.Request, resp *AgentResponse, a db.Agent) {
	if err := h.attachPoolPresence(r.Context(), resp, a, requestUserID(r)); err != nil {
		slog.Warn("agent response: load pool machines failed",
			append(logger.RequestAttrs(r), "error", err, "agent_id", uuidToString(a.ID))...)
	}
}

// TaskPlacementResponse is the public view of agent_task_queue.placement:
// which placement rule chose the run's machine and, when the rebalancer moved
// it, from which runtime and why. The pool originator stays server-side.
type TaskPlacementResponse struct {
	Rule       string `json:"rule"`
	PlacedAt   string `json:"placed_at,omitempty"`
	MovedFrom  string `json:"moved_from,omitempty"`
	MoveReason string `json:"move_reason,omitempty"`
}

// taskPlacementToResponse decodes a stored placement; nil when the task has
// none (bound agents) or it cannot be read.
func taskPlacementToResponse(raw []byte) *TaskPlacementResponse {
	if len(raw) == 0 {
		return nil
	}
	var p service.TaskPlacement
	if err := json.Unmarshal(raw, &p); err != nil || p.Rule == "" {
		return nil
	}
	out := &TaskPlacementResponse{
		Rule:       string(p.Rule),
		MovedFrom:  p.MovedFrom,
		MoveReason: p.MoveReason,
	}
	if !p.PlacedAt.IsZero() {
		out.PlacedAt = p.PlacedAt.UTC().Format(time.RFC3339)
	}
	return out
}

// relocateAfterPoolToolChange moves a pooled agent's queued runs off the
// runtimes that cannot run its new tool. It runs after the update commits and
// holds no locks, so each move's agent lock cannot invert the runtime -> agent
// order. Failure only delays the move: the rebalancer sweep re-places queued
// runs whose runtime became ineligible.
func (h *Handler) relocateAfterPoolToolChange(r *http.Request, agentID pgtype.UUID) {
	if h.TaskService == nil {
		return
	}
	runtimeIDs, err := h.Queries.ListAgentQueuedTaskRuntimeIDs(r.Context(), agentID)
	if err != nil {
		slog.Warn("update agent: list queued runtimes after tool change failed; the rebalancer will retry",
			append(logger.RequestAttrs(r), "error", err, "agent_id", uuidToString(agentID))...)
		return
	}
	moved, err := h.TaskService.RelocateIneligiblePooledQueuedTasks(r.Context(), runtimeIDs, service.PoolMoveReasonToolChanged)
	if err != nil {
		slog.Warn("update agent: relocating queued runs after tool change failed; the rebalancer will retry",
			append(logger.RequestAttrs(r), "error", err, "agent_id", uuidToString(agentID), "moved", moved)...)
	} else if moved > 0 {
		slog.Info("update agent: relocated queued runs after tool change",
			append(logger.RequestAttrs(r), "agent_id", uuidToString(agentID), "moved", moved)...)
	}
}
