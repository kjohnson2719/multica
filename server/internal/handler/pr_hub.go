package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/prhub"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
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

// PRHubWeek is one weekly bucket of the insights response.
type PRHubWeek struct {
	WeekStart              time.Time `json:"week_start"`
	Opened                 int       `json:"opened"`
	Merged                 int       `json:"merged"`
	MedianFirstReviewHours *float64  `json:"median_first_review_hours"`
}

// PRHubHeadline is the summary above the insights chart.
type PRHubHeadline struct {
	Open                       int      `json:"open"`
	Drafts                     int      `json:"drafts"`
	OpenOverWeek               int      `json:"open_over_week"`
	MedianFirstReviewHours     *float64 `json:"median_first_review_hours"`
	PrevMedianFirstReviewHours *float64 `json:"prev_median_first_review_hours"`
	MergedThisWeek             int      `json:"merged_this_week"`
	MergedLastWeek             int      `json:"merged_last_week"`
}

// PRHubInsightsResponse is the body of GET /api/pull-requests/insights.
type PRHubInsightsResponse struct {
	Weeks    []PRHubWeek   `json:"weeks"`
	Headline PRHubHeadline `json:"headline"`
}

// prHubInsightsWindow is how far back the insights query reaches: the eight
// weekly buckets plus the part of the current week already elapsed.
const prHubInsightsWindow = 63 * 24 * time.Hour

// GetPullRequestInsights returns weekly pull request activity for the
// workspace, optionally scoped to one repo with ?repo=owner/name.
func (h *Handler) GetPullRequestInsights(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsUUID, ok := parseUUIDOrBadRequest(w, h.resolveWorkspaceID(r), "workspace_id")
	if !ok {
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	owner, name, _ := strings.Cut(repo, "/")
	if repo != "" && (owner == "" || name == "" || strings.Contains(name, "/")) {
		writeError(w, http.StatusBadRequest, "repo must be owner/name")
		return
	}

	now := time.Now()
	rows, err := h.Queries.ListPRHubPullRequestsSince(ctx, db.ListPRHubPullRequestsSinceParams{
		WorkspaceID: wsUUID,
		Since:       pgtype.Timestamptz{Time: now.Add(-prHubInsightsWindow), Valid: true},
	})
	if err != nil {
		slog.Warn("pr hub insights failed", "step", "pull requests", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to compute insights")
		return
	}
	open, err := h.Queries.ListPRHubOpenPullRequests(ctx, wsUUID)
	if err != nil {
		slog.Warn("pr hub insights failed", "step", "open pull requests", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to compute insights")
		return
	}
	if repo != "" {
		otherRepo := func(pr db.PrHubPullRequest) bool {
			return !strings.EqualFold(pr.RepoOwner, owner) || !strings.EqualFold(pr.RepoName, name)
		}
		rows = slices.DeleteFunc(rows, otherRepo)
		open = slices.DeleteFunc(open, otherRepo)
	}

	in := prhub.ComputeInsights(rows, open, now)
	resp := PRHubInsightsResponse{
		Weeks: make([]PRHubWeek, 0, len(in.Weeks)),
		Headline: PRHubHeadline{
			Open:                       in.Headline.Open,
			Drafts:                     in.Headline.Drafts,
			OpenOverWeek:               in.Headline.OpenOverWeek,
			MedianFirstReviewHours:     in.Headline.MedianFirstReviewHours,
			PrevMedianFirstReviewHours: in.Headline.PrevMedianFirstReviewHours,
			MergedThisWeek:             in.Headline.MergedThisWeek,
			MergedLastWeek:             in.Headline.MergedLastWeek,
		},
	}
	for _, wk := range in.Weeks {
		resp.Weeks = append(resp.Weeks, PRHubWeek{
			WeekStart:              wk.WeekStart,
			Opened:                 wk.Opened,
			Merged:                 wk.Merged,
			MedianFirstReviewHours: wk.MedianFirstReviewHours,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// RefreshPullRequests enqueues a sweep of the workspace's installations
// regardless of how fresh the data is. The sync runs in the background and
// clients refetch on the pr_hub:changed event, so it answers 202 with whether
// a sync is pending.
func (h *Handler) RefreshPullRequests(w http.ResponseWriter, r *http.Request) {
	wsUUID, ok := parseUUIDOrBadRequest(w, h.resolveWorkspaceID(r), "workspace_id")
	if !ok {
		return
	}
	pending := h.PRHub.RequestSweep(r.Context(), wsUUID)
	writeJSON(w, http.StatusAccepted, map[string]bool{"pending": pending})
}

// ── Hidden repos ────────────────────────────────────────────────────────────

const prHubMaxHiddenRepos = 500

var prHubRepoPattern = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

// PRHubHiddenReposBody is the body of the hidden-repos GET and PUT.
type PRHubHiddenReposBody struct {
	Repos []string `json:"repos"`
}

func prHubHiddenRepos(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID) ([]string, error) {
	rows, err := q.ListPRHubHiddenRepos(ctx, wsUUID)
	if err != nil {
		return nil, err
	}
	repos := make([]string, 0, len(rows))
	for _, row := range rows {
		repos = append(repos, row.RepoOwner+"/"+row.RepoName)
	}
	return repos, nil
}

// ListPRHubHiddenRepos returns the repos hidden from the workspace hub.
func (h *Handler) ListPRHubHiddenRepos(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	repos, err := prHubHiddenRepos(r.Context(), h.Queries, wsUUID)
	if err != nil {
		slog.Warn("pr hub hidden repos failed", "step", "list", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to list hidden repos")
		return
	}
	writeJSON(w, http.StatusOK, PRHubHiddenReposBody{Repos: repos})
}

// ReplacePRHubHiddenRepos replaces the workspace's whole hidden set. Owner or
// admin only.
func (h *Handler) ReplacePRHubHiddenRepos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin")
	if !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	var req PRHubHiddenReposBody
	if err := decodePRHubBody(w, r, &req); err != nil || req.Repos == nil {
		writeError(w, http.StatusBadRequest, "repos must be an array")
		return
	}
	if len(req.Repos) > prHubMaxHiddenRepos {
		writeError(w, http.StatusBadRequest, "too many repos")
		return
	}
	seen := make(map[string]bool, len(req.Repos))
	var unique []string
	for _, repo := range req.Repos {
		if !prHubRepoPattern.MatchString(repo) {
			writeError(w, http.StatusBadRequest, "repos must be owner/name")
			return
		}
		key := strings.ToLower(repo)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}

	fail := func(step string, err error) {
		slog.Warn("pr hub hidden repos failed", "step", step, "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to update hidden repos")
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		fail("begin", err)
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.DeletePRHubHiddenRepos(ctx, wsUUID); err != nil {
		fail("delete", err)
		return
	}
	for _, repo := range unique {
		owner, name, _ := strings.Cut(repo, "/")
		if err := qtx.InsertPRHubHiddenRepo(ctx, db.InsertPRHubHiddenRepoParams{
			WorkspaceID: wsUUID, RepoOwner: owner, RepoName: name, HiddenBy: member.UserID,
		}); err != nil {
			fail("insert", err)
			return
		}
	}
	stored, err := prHubHiddenRepos(ctx, qtx, wsUUID)
	if err != nil {
		fail("read back", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail("commit", err)
		return
	}
	h.publishPRHubChanged(ctx, wsUUID)
	writeJSON(w, http.StatusOK, PRHubHiddenReposBody{Repos: stored})
}

// ── Saved views ─────────────────────────────────────────────────────────────

const (
	prHubMaxViewNameLen    = 60
	prHubMaxFilterValueLen = 200
)

var prHubViewFilterKeys = []string{"author", "status", "issue", "q", "repo", "group"}

// PRHubSavedViewResponse is one saved view.
type PRHubSavedViewResponse struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Filters   json.RawMessage `json:"filters"`
	Position  int32           `json:"position"`
	CreatedBy string          `json:"created_by"`
}

func prHubSavedViewToResponse(v db.PrHubSavedView) PRHubSavedViewResponse {
	filters := json.RawMessage(v.Filters)
	if len(filters) == 0 {
		filters = json.RawMessage("{}")
	}
	return PRHubSavedViewResponse{
		ID:        uuidToString(v.ID),
		Name:      v.Name,
		Filters:   filters,
		Position:  v.Position,
		CreatedBy: uuidToString(v.CreatedBy),
	}
}

// parsePRHubViewName trims and bounds a saved view name.
func parsePRHubViewName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	return name, n >= 1 && n <= prHubMaxViewNameLen
}

// parsePRHubViewFilters validates a filters object and returns its stored
// JSON: only the known keys, each a string of bounded length.
func parsePRHubViewFilters(raw json.RawMessage) ([]byte, bool) {
	var filters map[string]any
	if err := json.Unmarshal(raw, &filters); err != nil || filters == nil {
		return nil, false
	}
	for key, value := range filters {
		s, isString := value.(string)
		if !slices.Contains(prHubViewFilterKeys, key) || !isString || utf8.RuneCountInString(s) > prHubMaxFilterValueLen {
			return nil, false
		}
	}
	out, err := json.Marshal(filters)
	return out, err == nil
}

// ListPRHubSavedViews returns the workspace saved views.
func (h *Handler) ListPRHubSavedViews(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	rows, err := h.Queries.ListPRHubSavedViews(r.Context(), wsUUID)
	if err != nil {
		slog.Warn("pr hub saved views failed", "step", "list", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to list views")
		return
	}
	views := make([]PRHubSavedViewResponse, 0, len(rows))
	for _, row := range rows {
		views = append(views, prHubSavedViewToResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": views})
}

// CreatePRHubSavedView saves a named filter set, appended after the
// workspace existing views. Any member may create one.
func (h *Handler) CreatePRHubSavedView(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return
	}
	var req struct {
		Name    string          `json:"name"`
		Filters json.RawMessage `json:"filters"`
	}
	if err := decodePRHubBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name, ok := parsePRHubViewName(req.Name)
	if !ok {
		writeError(w, http.StatusBadRequest, "name must be 1-60 characters")
		return
	}
	filters, ok := parsePRHubViewFilters(req.Filters)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid filters")
		return
	}
	existing, err := h.Queries.ListPRHubSavedViews(ctx, wsUUID)
	if err != nil {
		slog.Warn("pr hub saved views failed", "step", "positions", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to create view")
		return
	}
	var position int32
	for _, v := range existing {
		position = max(position, v.Position+1)
	}
	view, err := h.Queries.CreatePRHubSavedView(ctx, db.CreatePRHubSavedViewParams{
		WorkspaceID: wsUUID, CreatedBy: member.UserID, Name: name, Filters: filters, Position: position,
	})
	if err != nil {
		slog.Warn("pr hub saved views failed", "step", "create", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to create view")
		return
	}
	h.publishPRHubChanged(ctx, wsUUID)
	writeJSON(w, http.StatusCreated, prHubSavedViewToResponse(view))
}

// loadPRHubSavedViewForEdit resolves {viewId} in the caller workspace and
// checks the caller may change it: its creator, or an owner or admin.
func (h *Handler) loadPRHubSavedViewForEdit(w http.ResponseWriter, r *http.Request) (db.PrHubSavedView, pgtype.UUID, bool) {
	workspaceID := h.resolveWorkspaceID(r)
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return db.PrHubSavedView{}, pgtype.UUID{}, false
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace_id")
	if !ok {
		return db.PrHubSavedView{}, pgtype.UUID{}, false
	}
	viewUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "viewId"), "view id")
	if !ok {
		return db.PrHubSavedView{}, pgtype.UUID{}, false
	}
	view, err := h.Queries.GetPRHubSavedView(r.Context(), db.GetPRHubSavedViewParams{ID: viewUUID, WorkspaceID: wsUUID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "view not found")
		} else {
			slog.Warn("pr hub saved views failed", "step", "get", "err", err.Error())
			writeError(w, http.StatusInternalServerError, "failed to load view")
		}
		return db.PrHubSavedView{}, pgtype.UUID{}, false
	}
	if view.CreatedBy != member.UserID && !roleAllowed(member.Role, "owner", "admin") {
		writeError(w, http.StatusForbidden, "insufficient permissions")
		return db.PrHubSavedView{}, pgtype.UUID{}, false
	}
	return view, wsUUID, true
}

// UpdatePRHubSavedView changes a saved view name, filters or position.
func (h *Handler) UpdatePRHubSavedView(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	view, wsUUID, ok := h.loadPRHubSavedViewForEdit(w, r)
	if !ok {
		return
	}
	var req struct {
		Name     *string         `json:"name"`
		Filters  json.RawMessage `json:"filters"`
		Position *int32          `json:"position"`
	}
	if err := decodePRHubBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	params := db.UpdatePRHubSavedViewParams{
		ID: view.ID, WorkspaceID: wsUUID,
	}
	if req.Name != nil {
		name, ok := parsePRHubViewName(*req.Name)
		if !ok {
			writeError(w, http.StatusBadRequest, "name must be 1-60 characters")
			return
		}
		params.Name = pgtype.Text{String: name, Valid: true}
	}
	if req.Filters != nil {
		filters, ok := parsePRHubViewFilters(req.Filters)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid filters")
			return
		}
		params.Filters = filters
	}
	if req.Position != nil {
		if *req.Position < 0 {
			writeError(w, http.StatusBadRequest, "position must not be negative")
			return
		}
		params.Position = pgtype.Int4{Int32: *req.Position, Valid: true}
	}
	updated, err := h.Queries.UpdatePRHubSavedView(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "view not found")
			return
		}
		slog.Warn("pr hub saved views failed", "step", "update", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to update view")
		return
	}
	h.publishPRHubChanged(ctx, wsUUID)
	writeJSON(w, http.StatusOK, prHubSavedViewToResponse(updated))
}

// DeletePRHubSavedView removes a saved view.
func (h *Handler) DeletePRHubSavedView(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	view, wsUUID, ok := h.loadPRHubSavedViewForEdit(w, r)
	if !ok {
		return
	}
	n, err := h.Queries.DeletePRHubSavedView(ctx, db.DeletePRHubSavedViewParams{ID: view.ID, WorkspaceID: wsUUID})
	if err != nil {
		slog.Warn("pr hub saved views failed", "step", "delete", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to delete view")
		return
	}
	if n == 0 {
		writeError(w, http.StatusNotFound, "view not found")
		return
	}
	h.publishPRHubChanged(ctx, wsUUID)
	w.WriteHeader(http.StatusNoContent)
}

// prHubMaxBodyBytes caps the JSON bodies of the hub write endpoints.
const prHubMaxBodyBytes = 64 << 10

// decodePRHubBody decodes a size-capped JSON request body into dst.
func decodePRHubBody(w http.ResponseWriter, r *http.Request, dst any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, prHubMaxBodyBytes)).Decode(dst)
}

// ── Link, create issue and hand off ─────────────────────────────────────────

// loadPRHubPullRequest resolves {owner}/{repo}/{number} to the caller
// workspace's hub row. Owner and repo match case-insensitively.
func (h *Handler) loadPRHubPullRequest(w http.ResponseWriter, r *http.Request) (db.PrHubPullRequest, pgtype.UUID, bool) {
	wsUUID, ok := parseUUIDOrBadRequest(w, h.resolveWorkspaceID(r), "workspace_id")
	if !ok {
		return db.PrHubPullRequest{}, pgtype.UUID{}, false
	}
	number, err := strconv.ParseInt(chi.URLParam(r, "number"), 10, 32)
	if err != nil || number <= 0 {
		writeError(w, http.StatusBadRequest, "number must be a positive integer")
		return db.PrHubPullRequest{}, pgtype.UUID{}, false
	}
	pr, err := h.Queries.GetPRHubPullRequest(r.Context(), db.GetPRHubPullRequestParams{
		WorkspaceID: wsUUID,
		RepoOwner:   chi.URLParam(r, "owner"),
		RepoName:    chi.URLParam(r, "repo"),
		Number:      int32(number),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "pull request not found")
		} else {
			slog.Warn("pr hub action failed", "step", "pull request", "err", err.Error())
			writeError(w, http.StatusInternalServerError, "failed to load pull request")
		}
		return db.PrHubPullRequest{}, pgtype.UUID{}, false
	}
	return pr, wsUUID, true
}

// ensureMirrorPullRequest returns the workspace's github_pull_request row for
// a hub pull request, creating it from hub data when the GitHub webhooks have
// not mirrored it yet. Issues link to that row, so linking works for any PR
// the hub shows.
func (h *Handler) ensureMirrorPullRequest(ctx context.Context, wsID pgtype.UUID, pr db.PrHubPullRequest) (db.GithubPullRequest, error) {
	key := db.GetGitHubPullRequestParams{
		WorkspaceID: wsID, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, PrNumber: pr.Number,
	}
	existing, err := h.Queries.GetGitHubPullRequest(ctx, key)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	// The mirror's PR times are required; a hub row GitHub reported none for
	// falls back to when the hub last synced it.
	createdAt, updatedAt := pr.GhCreatedAt, pr.GhUpdatedAt
	if !createdAt.Valid {
		createdAt = pr.SyncedAt
	}
	if !updatedAt.Valid {
		updatedAt = pr.SyncedAt
	}
	row, err := h.Queries.UpsertGitHubPullRequest(ctx, db.UpsertGitHubPullRequestParams{
		WorkspaceID:    wsID,
		InstallationID: pr.InstallationID,
		RepoOwner:      pr.RepoOwner,
		RepoName:       pr.RepoName,
		PrNumber:       pr.Number,
		Title:          pr.Title,
		State:          pr.State,
		HtmlUrl:        pr.Url,
		PrCreatedAt:    createdAt,
		PrUpdatedAt:    updatedAt,
		HeadSha:        pr.HeadSha.String,
		Additions:      pr.Additions,
		Deletions:      pr.Deletions,
		ChangedFiles:   pr.ChangedFiles,
		Branch:         pr.HeadRef,
		AuthorLogin:    pr.AuthorLogin,
		MergedAt:       pr.MergedAt,
		ClosedAt:       pr.ClosedAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A webhook mirrored a newer version between the read and the
		// upsert, so the upsert left it alone. Use that row.
		return h.Queries.GetGitHubPullRequest(ctx, key)
	}
	return row, err
}

// linkPRHubIssue links an issue to a mirrored pull request the way a member's
// manual link does (LinkIssuePullRequest), then tells the hub to refetch.
func (h *Handler) linkPRHubIssue(r *http.Request, userID string, issue db.Issue, mirror db.GithubPullRequest) error {
	ctx := r.Context()
	workspaceID := uuidToString(issue.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	rows, err := h.Queries.LinkIssueToPullRequestManually(ctx, db.LinkIssueToPullRequestManuallyParams{
		IssueID: issue.ID, PullRequestID: mirror.ID, LinkedByID: optionalActorUUID(actorID),
	})
	if err == nil {
		err = h.Queries.DeletePullRequestExclusion(ctx, db.DeletePullRequestExclusionParams{IssueID: issue.ID, PullRequestID: mirror.ID})
	}
	if err != nil {
		return err
	}
	if rows > 0 {
		pr := linkedPR{
			ID: mirror.ID, Provider: "github", Number: mirror.PrNumber,
			RepoOwner: mirror.RepoOwner, RepoName: mirror.RepoName, URL: mirror.HtmlUrl, github: true,
		}
		h.recordIssueActivity(ctx, issue.WorkspaceID, issue.ID, actorType, actorID, "pr_linked", pr.activityDetails())
		h.maybeAutoCompleteIssue(ctx, issue.WorkspaceID, issue.ID, nil)
	}
	h.publishIssuePullRequestsChanged(workspaceID, issue.ID)
	h.publishPRHubChanged(ctx, issue.WorkspaceID)
	return nil
}

// LinkPullRequestIssue (POST /api/pull-requests/{owner}/{repo}/{number}/issues)
// links an existing issue to a hub pull request. Linking a linked pair again
// succeeds without change.
func (h *Handler) LinkPullRequestIssue(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	var req struct {
		IssueID string `json:"issue_id"`
	}
	if err := decodePRHubBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, ok := parseUUIDOrBadRequest(w, req.IssueID, "issue_id"); !ok {
		return
	}
	pr, wsUUID, ok := h.loadPRHubPullRequest(w, r)
	if !ok {
		return
	}
	issue, ok := h.loadIssueForUser(w, r, req.IssueID)
	if !ok {
		return
	}
	mirror, err := h.ensureMirrorPullRequest(r.Context(), wsUUID, pr)
	if err == nil {
		err = h.linkPRHubIssue(r, userID, issue, mirror)
	}
	if err != nil {
		slog.Warn("pr hub link failed", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to link pull request")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"issue_id":        uuidToString(issue.ID),
		"pull_request_id": uuidToString(mirror.ID),
	})
}

// createPRHubIssue creates a Todo issue outside any project, as the issue
// create endpoint does, and returns it in that endpoint's response shape. An
// agent assignee gets its run enqueued by the service.
func (h *Handler) createPRHubIssue(w http.ResponseWriter, r *http.Request, wsUUID pgtype.UUID, userID, title, description string, assigneeType pgtype.Text, assigneeID pgtype.UUID) (service.IssueCreateResult, IssueResponse, bool) {
	ctx := r.Context()
	status, ok := h.resolveIssueStatusKey(w, r, wsUUID, "todo")
	if !ok {
		return service.IssueCreateResult{}, IssueResponse{}, false
	}
	outside, err := issueworkflow.OutsideProject(ctx, h.Queries, wsUUID)
	if err != nil {
		slog.Warn("pr hub create issue failed", "step", "workflow", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to resolve project workflow")
		return service.IssueCreateResult{}, IssueResponse{}, false
	}
	if err := issueworkflow.CheckStatusOutsideProject(outside, status); err != nil {
		writeIssueWorkflowError(w, err)
		return service.IssueCreateResult{}, IssueResponse{}, false
	}

	creatorType, creatorID := h.resolveActor(r, userID, uuidToString(wsUUID))
	prefix := h.getIssuePrefix(ctx, wsUUID)
	fillCreated := h.newStatusCategoryFiller(ctx, wsUUID, projectaccess.Hidden{}, nil)
	analyticsAgentID := ""
	if assigneeType.String == "agent" {
		analyticsAgentID = uuidToString(assigneeID)
	}
	res, err := h.IssueService.Create(ctx, service.IssueCreateParams{
		WorkspaceID:  wsUUID,
		Title:        title,
		Description:  strToText(description),
		Status:       status,
		Priority:     "none",
		AssigneeType: assigneeType,
		AssigneeID:   assigneeID,
		CreatorType:  creatorType,
		CreatorID:    parseUUID(creatorID),
	}, service.IssueCreateOpts{
		ActorID:          creatorID,
		AnalyticsAgentID: analyticsAgentID,
		Platform:         func() string { p, _, _ := middleware.ClientMetadataFromContext(ctx); return p }(),
		BroadcastPayload: func(issue db.Issue, _ []db.Attachment, labels []db.IssueLabel) map[string]any {
			payload := issueToResponse(issue, prefix)
			fillCreated(&payload)
			labelResponses := labelsToResponse(labels)
			payload.Labels = &labelResponses
			return map[string]any{"issue": publicBlockerResponse(payload)}
		},
	})
	switch {
	case writeIfFieldTooLong(w, err):
	case errors.Is(err, service.ErrActiveDuplicate):
		existing := issueToResponse(*res.DuplicateIssue, prefix)
		h.fillStatusCategory(ctx, wsUUID, projectaccess.Hidden{}, &existing)
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":  "active_duplicate_issue",
			"error": duplicateIssueMessage(existing),
			"issue": existing,
		})
	case errors.Is(err, service.ErrIssueStatusUnavailable):
		writeError(w, http.StatusConflict,
			"the target status was archived while this request was in flight; reload the status list and retry")
	case writeIssueNumberCollision(w, err):
	case err != nil:
		slog.Warn("pr hub create issue failed", "step", "create", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to create issue")
	default:
		resp := issueToResponse(res.Issue, prefix)
		fillCreated(&resp)
		labelResponses := labelsToResponse(res.Labels)
		resp.Labels = &labelResponses
		return res, resp, true
	}
	return service.IssueCreateResult{}, IssueResponse{}, false
}

// CreateIssueFromPullRequest (POST /api/pull-requests/{owner}/{repo}/{number}/issue)
// creates an unassigned Todo issue titled after the pull request, with its URL
// as the description, and links it.
func (h *Handler) CreateIssueFromPullRequest(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	pr, wsUUID, ok := h.loadPRHubPullRequest(w, r)
	if !ok {
		return
	}
	mirror, err := h.ensureMirrorPullRequest(r.Context(), wsUUID, pr)
	if err != nil {
		slog.Warn("pr hub create issue failed", "step", "mirror", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to create issue")
		return
	}
	res, resp, ok := h.createPRHubIssue(w, r, wsUUID, userID, pr.Title, pr.Url, pgtype.Text{}, pgtype.UUID{})
	if !ok {
		return
	}
	if err := h.linkPRHubIssue(r, userID, res.Issue, mirror); err != nil {
		slog.Warn("pr hub create issue failed", "step", "link", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "issue created but linking the pull request failed")
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// prHubHandoffTitles holds the issue title of each hand-off kind, filled with
// the repo and the PR number.
var prHubHandoffTitles = map[string]string{
	"fix_checks":        "Fix failing checks on %s #%d",
	"address_review":    "Address review comments on %s #%d",
	"resolve_conflicts": "Resolve merge conflicts on %s #%d",
	"first_review":      "First-pass review of %s #%d",
}

// prHubHandoffText builds the title and Markdown description of a hand-off
// issue. kind must be a key of prHubHandoffTitles.
func prHubHandoffText(kind string, pr db.PrHubPullRequest) (string, string) {
	repo := pr.RepoOwner + "/" + pr.RepoName
	lines := []string{pr.Url, "Head branch: " + pr.HeadRef.String}
	switch kind {
	case "fix_checks":
		// Only the rollup is stored, not which checks failed.
		lines = append(lines, "Checks: failing")
	case "address_review":
		if logins := prHubChangesRequestedBy(pr.Reviews); len(logins) > 0 {
			lines = append(lines, "Changes requested by: @"+strings.Join(logins, ", @"))
		}
	}
	if kind == "first_review" {
		lines = append(lines, "Review the PR and leave comments on GitHub. Do not push commits.")
	} else {
		lines = append(lines, fmt.Sprintf("Check out this PR with `gh pr checkout %d -R %s` and push your fixes to its existing branch. Do not open a new pull request.", pr.Number, repo))
	}
	return fmt.Sprintf(prHubHandoffTitles[kind], repo, pr.Number), strings.Join(lines, "\n\n")
}

// prHubChangesRequestedBy returns, sorted, the reviewers whose latest review
// in the stored reviews JSON requests changes.
func prHubChangesRequestedBy(raw []byte) []string {
	var reviews []prhub.Review
	if json.Unmarshal(raw, &reviews) != nil {
		return nil
	}
	latest := map[string]prhub.Review{}
	for _, rv := range reviews {
		if prev, seen := latest[rv.Login]; !seen || rv.SubmittedAt.After(prev.SubmittedAt) {
			latest[rv.Login] = rv
		}
	}
	var logins []string
	for login, rv := range latest {
		if login != "" && rv.State == "CHANGES_REQUESTED" {
			logins = append(logins, login)
		}
	}
	slices.Sort(logins)
	return logins
}

// HandOffPullRequest (POST /api/pull-requests/{owner}/{repo}/{number}/handoff)
// creates a Todo issue assigned to an agent that tells it what to do on the
// pull request, links the issue, and returns it with the agent's queued task.
func (h *Handler) HandOffPullRequest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	var req struct {
		Kind    string `json:"kind"`
		AgentID string `json:"agent_id"`
	}
	if err := decodePRHubBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, known := prHubHandoffTitles[req.Kind]; !known {
		writeError(w, http.StatusBadRequest, "kind must be fix_checks, address_review, resolve_conflicts or first_review")
		return
	}
	agentUUID, ok := parseUUIDOrBadRequest(w, req.AgentID, "agent_id")
	if !ok {
		return
	}
	pr, wsUUID, ok := h.loadPRHubPullRequest(w, r)
	if !ok {
		return
	}
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentUUID, WorkspaceID: wsUUID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("pr hub handoff failed", "step", "agent", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to load agent")
		return
	}
	if err != nil || agent.Kind != "user" {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	repos, err := h.workspaceRepoSet(ctx, wsUUID)
	if err != nil {
		slog.Warn("pr hub handoff failed", "step", "repos", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to load workspace repos")
		return
	}
	if !repos[strings.ToLower(pr.RepoOwner+"/"+pr.RepoName)] {
		writeErrorCode(w, http.StatusConflict, "repo_not_in_workspace", "add this repository to the workspace before handing the pull request to an agent")
		return
	}
	assigneeType := pgtype.Text{String: "agent", Valid: true}
	if status, msg := h.validateAssigneePair(ctx, r, uuidToString(wsUUID), assigneeType, agent.ID); status != 0 {
		writeError(w, status, msg)
		return
	}

	mirror, err := h.ensureMirrorPullRequest(ctx, wsUUID, pr)
	if err != nil {
		slog.Warn("pr hub handoff failed", "step", "mirror", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "failed to hand off pull request")
		return
	}
	title, description := prHubHandoffText(req.Kind, pr)
	res, resp, ok := h.createPRHubIssue(w, r, wsUUID, userID, title, description, assigneeType, agent.ID)
	if !ok {
		return
	}
	if err := h.linkPRHubIssue(r, userID, res.Issue, mirror); err != nil {
		slog.Warn("pr hub handoff failed", "step", "link", "err", err.Error())
		writeError(w, http.StatusInternalServerError, "issue created but linking the pull request failed")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"issue":            resp,
		"assigned_task_id": uuidToPtr(res.AssignedTaskID),
	})
}
