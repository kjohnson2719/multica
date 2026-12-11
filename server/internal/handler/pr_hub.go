package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/prhub"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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

// PRHubLinkedIssue is an issue linked to a hub pull request.
type PRHubLinkedIssue struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	Status     string `json:"status"`
}

// PRHubPullItem is one pull request row of the hub list. Nullable GitHub
// fields are JSON null when GitHub reported nothing. agent_name is null for a
// human PR, the agent's name for an agent PR, and "" for a PR the workspace's
// GitHub App opened in bot mode that matches no agent branch.
type PRHubPullItem struct {
	Repo            string             `json:"repo"`
	Number          int32              `json:"number"`
	Title           string             `json:"title"`
	URL             string             `json:"url"`
	State           string             `json:"state"`
	Draft           bool               `json:"draft"`
	Author          *string            `json:"author"`
	AuthorType      *string            `json:"author_type"`
	AgentName       *string            `json:"agent_name"`
	Head            *string            `json:"head"`
	HeadSHA         *string            `json:"head_sha"`
	Base            *string            `json:"base"`
	CreatedAt       *string            `json:"created_at"`
	UpdatedAt       *string            `json:"updated_at"`
	ReviewDecision  *string            `json:"review_decision"`
	CheckStatus     *string            `json:"check_status"`
	Mergeable       *string            `json:"mergeable"`
	Additions       int32              `json:"additions"`
	Deletions       int32              `json:"deletions"`
	ChangedFiles    int32              `json:"changed_files"`
	ReviewRequests  json.RawMessage    `json:"review_requests"`
	Reviews         json.RawMessage    `json:"reviews"`
	LinkedIssues    []PRHubLinkedIssue `json:"linked_issues"`
	RepoInWorkspace bool               `json:"repo_in_workspace"`
}

// PRHubListResponse is the body of GET /api/pull-requests.
type PRHubListResponse struct {
	Items       []PRHubPullItem `json:"items"`
	ViewerLogin *string         `json:"viewer_login"`
	SyncedAt    *string         `json:"synced_at"`
	StaleRepos  []string        `json:"stale_repos"`
	Pending     bool            `json:"pending"`
}

// workspaceRepoSet returns the workspace's registered repos as lowercase
// "owner/name" keys. Entries that are not GitHub URLs are skipped.
// Used by the hand-off endpoint (Task 10); do not remove as dead code.
func (h *Handler) workspaceRepoSet(ctx context.Context, wsID pgtype.UUID) (map[string]bool, error) {
	ws, err := h.Queries.GetWorkspace(ctx, wsID)
	if err != nil {
		return nil, err
	}
	return repoSetFromWorkspace(ws), nil
}

func repoSetFromWorkspace(ws db.Workspace) map[string]bool {
	set := map[string]bool{}
	for _, repo := range parseWorkspaceRepos(ws.Repos) {
		if owner, name, ok := parseGitHubOwnerRepo(repo.URL); ok {
			set[owner+"/"+name] = true
		}
	}
	return set
}

// prHubAgentNames maps each agent's branch segment to its display name.
func (h *Handler) prHubAgentNames(ctx context.Context, wsID pgtype.UUID) (map[string]string, error) {
	agents, err := h.Queries.ListAgents(ctx, wsID)
	if err != nil {
		return nil, err
	}
	display := make([]string, 0, len(agents))
	for _, a := range agents {
		display = append(display, a.Name)
	}
	return agentBranchNames(display), nil
}

// agentBranchNames maps branch segments to display names. A segment that more
// than one agent sanitizes to is ambiguous, so it is left unmapped rather than
// attributed to whichever agent happened to be listed last.
func agentBranchNames(displayNames []string) map[string]string {
	names := make(map[string]string, len(displayNames))
	ambiguous := map[string]bool{}
	for _, name := range displayNames {
		segment := execenv.SanitizeAgentBranchName(name)
		if _, taken := names[segment]; taken {
			ambiguous[segment] = true
			continue
		}
		names[segment] = name
	}
	for segment := range ambiguous {
		delete(names, segment)
	}
	return names
}

// jsonArrayOrEmpty keeps a stored JSON array as is and falls back to [] so the
// client never sees null.
func jsonArrayOrEmpty(raw []byte) json.RawMessage {
	var probe []json.RawMessage
	if json.Unmarshal(raw, &probe) != nil || probe == nil {
		return json.RawMessage("[]")
	}
	return json.RawMessage(raw)
}

// ListPullRequests returns the workspace's open and draft pull requests from
// every visible repo, most recently updated first.
func (h *Handler) ListPullRequests(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, wsID, "workspace_id")
	if !ok {
		return
	}
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	hidden, ok := h.requestHiddenProjects(w, r, wsID)
	if !ok {
		return
	}
	fail := func(step string, err error) {
		slog.Warn("pr hub list failed", "step", step, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to list pull requests")
	}

	pending := h.PRHub.RequestSweepIfStale(ctx, wsUUID)

	rows, err := h.Queries.ListPRHubOpenPullRequests(ctx, wsUUID)
	if err != nil {
		fail("pull requests", err)
		return
	}
	ws, err := h.Queries.GetWorkspace(ctx, wsUUID)
	if err != nil {
		fail("workspace", err)
		return
	}
	repoSet := repoSetFromWorkspace(ws)
	agentNames, err := h.prHubAgentNames(ctx, wsUUID)
	if err != nil {
		fail("agents", err)
		return
	}
	linkedRows, err := h.Queries.ListPRHubLinkedIssues(ctx, db.ListPRHubLinkedIssuesParams{
		WorkspaceID:      wsUUID,
		HiddenProjectIds: hidden.Param(),
	})
	if err != nil {
		fail("linked issues", err)
		return
	}
	prefix := issuePrefixForWorkspace(ws)
	linked := map[string][]PRHubLinkedIssue{}
	for _, l := range linkedRows {
		key := strings.ToLower(l.RepoOwner+"/"+l.RepoName) + "#" + strconv.Itoa(int(l.PrNumber))
		linked[key] = append(linked[key], PRHubLinkedIssue{
			ID:         uuidToString(l.IssueID),
			Identifier: prefix + "-" + strconv.Itoa(int(l.IssueNumber)),
			Title:      l.IssueTitle,
			Status:     l.IssueStatus,
		})
	}

	var viewerLogin *string
	if userUUID, err := util.ParseUUID(userID); err == nil {
		user, err := h.Queries.GetUser(ctx, userUUID)
		switch {
		case err == nil:
			viewerLogin = textToPtr(user.GithubLogin)
		case !errors.Is(err, pgx.ErrNoRows):
			fail("viewer", err)
			return
		}
	}

	botLogin := ""
	if workspaceAgentGitIdentityMode(ws.Settings) == AgentGitIdentityModeBot {
		if slug := githubAppSlug(); slug != "" {
			botLogin = strings.ToLower(slug + "[bot]")
		}
	}

	items := make([]PRHubPullItem, 0, len(rows))
	for _, pr := range rows {
		repo := pr.RepoOwner + "/" + pr.RepoName
		item := PRHubPullItem{
			Repo:            repo,
			Number:          pr.Number,
			Title:           pr.Title,
			URL:             pr.Url,
			State:           pr.State,
			Draft:           pr.State == "draft",
			Author:          textToPtr(pr.AuthorLogin),
			AuthorType:      textToPtr(pr.AuthorType),
			Head:            textToPtr(pr.HeadRef),
			HeadSHA:         textToPtr(pr.HeadSha),
			Base:            textToPtr(pr.BaseRef),
			ReviewDecision:  textToPtr(pr.ReviewDecision),
			CheckStatus:     textToPtr(pr.CheckStatus),
			Mergeable:       textToPtr(pr.Mergeable),
			Additions:       pr.Additions,
			Deletions:       pr.Deletions,
			ChangedFiles:    pr.ChangedFiles,
			ReviewRequests:  jsonArrayOrEmpty(pr.ReviewRequests),
			Reviews:         jsonArrayOrEmpty(pr.Reviews),
			LinkedIssues:    []PRHubLinkedIssue{},
			RepoInWorkspace: repoSet[strings.ToLower(repo)],
		}
		if pr.GhCreatedAt.Valid {
			s := timestampToString(pr.GhCreatedAt)
			item.CreatedAt = &s
		}
		if pr.GhUpdatedAt.Valid {
			s := timestampToString(pr.GhUpdatedAt)
			item.UpdatedAt = &s
		}
		if name, ok := prhub.AgentForBranch(pr.HeadRef.String, agentNames); ok {
			item.AgentName = &name
		} else if botLogin != "" && strings.ToLower(pr.AuthorLogin.String) == botLogin {
			unnamed := ""
			item.AgentName = &unnamed
		}
		if l := linked[strings.ToLower(repo)+"#"+strconv.Itoa(int(pr.Number))]; l != nil {
			item.LinkedIssues = l
		}
		items = append(items, item)
	}

	resp := PRHubListResponse{
		Items:       items,
		ViewerLogin: viewerLogin,
		StaleRepos:  h.PRHub.StaleRepos(wsUUID),
		Pending:     pending,
	}
	if resp.StaleRepos == nil {
		resp.StaleRepos = []string{}
	}
	newest, err := h.Queries.GetPRHubNewestSync(ctx, wsUUID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		fail("newest sync", err)
		return
	}
	if err == nil && newest.Valid {
		s := timestampToString(newest)
		resp.SyncedAt = &s
	}
	writeJSON(w, http.StatusOK, resp)
}
