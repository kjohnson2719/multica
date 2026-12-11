package handler

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// prHubNotifyHook is a test seam: when set, notifyPRHub delivers to it instead
// of the hub manager. Production code never sets it.
var prHubNotifyHook func(ctx context.Context, event string, body []byte)

// publishPRHubChanged tells a workspace's clients that the PR hub synced new
// data, so they refetch.
func (h *Handler) publishPRHubChanged(_ context.Context, wsID pgtype.UUID) {
	h.publish(protocol.EventPRHubChanged, uuidToString(wsID), "system", "", map[string]any{})
}

// notifyPRHub forwards a verified GitHub webhook to the hub sync. It does
// nothing while the pr_hub flag is off or the manager is absent.
func (h *Handler) notifyPRHub(ctx context.Context, event string, body []byte) {
	if h.PRHub == nil || !featureflags.PRHubEnabled(ctx, h.FeatureFlags) {
		return
	}
	notify := h.PRHub.Notify
	if prHubNotifyHook != nil {
		notify = prHubNotifyHook
	}
	notify(ctx, event, body)
}

// RequirePRHub answers 404 for every hub route while the pr_hub flag is off.
func (h *Handler) RequirePRHub(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !featureflags.PRHubEnabled(r.Context(), h.FeatureFlags) {
			writeError(w, http.StatusNotFound, "pr hub is disabled")
			return
		}
		next.ServeHTTP(w, r)
	})
}
