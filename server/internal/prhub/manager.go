package prhub

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	defaultDebounce      = 5 * time.Second
	defaultSweepInterval = 10 * time.Minute
	pruneInterval        = 24 * time.Hour
	// A page visit asks for a sweep when the newest row is older than this.
	staleAfter = 60 * time.Second
	retention  = 90 * 24 * time.Hour
	batchSize  = 10
	// Sweeps pause while less than this share of the rate budget is left.
	lowBudget = 0.2
	// GitHub's primary rate budget refills within an hour. A low reading older
	// than this is no longer trusted, so sweeps cannot stall forever on it.
	budgetWindow = time.Hour
	workerCount  = 4
	queueBuffer  = 1024
)

type jobKind uint8

const (
	jobRepo jobKind = iota
	jobSweep
	jobBackfill
)

// job is the queue unit and its dedup key. repo is set for jobRepo only.
type job struct {
	kind           jobKind
	installationID int64
	repo           RepoRef
}

type repoKey struct {
	installationID int64
	repo           RepoRef
}

// Manager keeps the hub's pull request rows in step with GitHub: webhook
// pushes (debounced per repo), a periodic sweep of every installation, a
// history backfill per installation and a daily retention prune. A nil
// Manager, or one built with a nil or disabled client, is inert.
type Manager struct {
	client    *Client
	queries   *db.Queries
	onChanged func(ctx context.Context, workspaceID pgtype.UUID)

	debounce time.Duration
	// sweepInterval paces the sweep loop. Zero disables the loop entirely
	// (sweeps, startup backfill and prune), which tests rely on.
	sweepInterval time.Duration
	now           func() time.Time

	queue chan job

	mu         sync.Mutex
	started    bool
	ctx        context.Context
	debouncing map[job]bool
	queued     map[job]bool
	running    map[job]bool
	// syncing holds the repos with a sync in flight; again marks those that
	// were asked for again meanwhile and get one more sync afterwards.
	syncing map[repoKey]bool
	again   map[repoKey]bool
	paused  map[int64]time.Time
	// lowSince is when a sweep was first skipped for a low rate budget.
	lowSince map[int64]time.Time
	// stale maps workspace to the repos whose last sync failed.
	stale map[[16]byte]map[RepoRef]bool
}

// NewManager wires the sync. onChanged is called once per workspace whose rows
// a sync wrote. A nil client yields a disabled manager.
func NewManager(client *Client, queries *db.Queries, onChanged func(ctx context.Context, workspaceID pgtype.UUID)) *Manager {
	return &Manager{
		client:        client,
		queries:       queries,
		onChanged:     onChanged,
		debounce:      defaultDebounce,
		sweepInterval: defaultSweepInterval,
		now:           time.Now,
		queue:         make(chan job, queueBuffer),
		debouncing:    map[job]bool{},
		queued:        map[job]bool{},
		running:       map[job]bool{},
		syncing:       map[repoKey]bool{},
		again:         map[repoKey]bool{},
		paused:        map[int64]time.Time{},
		lowSince:      map[int64]time.Time{},
		stale:         map[[16]byte]map[RepoRef]bool{},
	}
}

// Enabled reports whether the manager will do anything.
func (m *Manager) Enabled() bool { return m != nil && m.client.Enabled() }

// Start launches the workers and, unless the sweep interval is zero, the loop
// that backfills new installations, sweeps every installation and prunes old
// history. It returns at once; everything stops when ctx ends.
func (m *Manager) Start(ctx context.Context) {
	if !m.Enabled() {
		return
	}
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.ctx = ctx
	m.mu.Unlock()

	for i := 0; i < workerCount; i++ {
		go m.worker(ctx)
	}
	if m.sweepInterval > 0 {
		go m.loop(ctx)
	}
}

func (m *Manager) loop(ctx context.Context) {
	m.enqueueBackfills(ctx)
	m.prune(ctx)
	sweep := time.NewTicker(m.sweepInterval)
	defer sweep.Stop()
	prune := time.NewTicker(pruneInterval)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			m.sweepAll(ctx)
		case <-prune.C:
			m.prune(ctx)
		}
	}
}

func (m *Manager) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-m.queue:
			m.mu.Lock()
			delete(m.queued, j)
			m.running[j] = true
			m.mu.Unlock()
			m.run(ctx, j)
			m.mu.Lock()
			delete(m.running, j)
			m.mu.Unlock()
		}
	}
}

func (m *Manager) run(ctx context.Context, j job) {
	switch j.kind {
	case jobRepo:
		// A paused installation waits outside the worker pool.
		if pause := m.pauseFor(j.installationID); pause > 0 {
			time.AfterFunc(pause, func() {
				if ctx.Err() == nil {
					m.enqueue(j)
				}
			})
			return
		}
		m.SyncRepos(ctx, j.installationID, []RepoRef{j.repo})
	case jobSweep:
		m.sweepInstallation(ctx, j.installationID)
	case jobBackfill:
		// Like a sweep, a backfill waits for the rate budget; the next sweep
		// tick queues it again while backfilled_at is unset.
		if m.backingOff(j.installationID) {
			return
		}
		if err := m.Backfill(ctx, j.installationID); err != nil {
			slog.Warn("prhub: backfill failed", "installation_id", j.installationID, "err", err.Error())
		}
	}
}

// enqueue adds a job unless the same job is already queued. A sweep or
// backfill that is running also absorbs a duplicate; a repo job does not, so
// an event during a repo sync leaves one more sync behind. Before Start has
// run there are no workers, so nothing is queued.
func (m *Manager) enqueue(j job) {
	m.mu.Lock()
	if !m.started || m.queued[j] || (j.kind != jobRepo && m.running[j]) {
		m.mu.Unlock()
		return
	}
	m.queued[j] = true
	m.mu.Unlock()
	select {
	case m.queue <- j:
	default:
		m.mu.Lock()
		delete(m.queued, j)
		m.mu.Unlock()
		slog.Warn("prhub: sync queue full, dropping job", "installation_id", j.installationID)
	}
}

// Notify handles a GitHub webhook delivery. Events for a repository enqueue a
// sync of that repo after the debounce; an installation event enqueues a
// backfill. Payloads it cannot read are ignored.
func (m *Manager) Notify(ctx context.Context, event string, body []byte) {
	if !m.Enabled() {
		return
	}
	var p struct {
		Action       string `json:"action"`
		Installation *struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Repository *struct {
			Name  string `json:"name"`
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"repository"`
	}
	if json.Unmarshal(body, &p) != nil || p.Installation == nil || p.Installation.ID == 0 {
		return
	}
	id := p.Installation.ID
	if event == "installation" {
		// A removed installation's rows will never sync again, so they are
		// closed. A removed or suspended installation cannot mint tokens.
		if p.Action == "deleted" {
			m.closeInstallation(ctx, id)
			return
		}
		if p.Action == "suspend" {
			return
		}
		// Re-backfill only an installation that has not been backfilled;
		// ordinary sweeps keep a backfilled one current.
		if st, err := m.queries.GetPRHubSyncState(ctx, id); err == nil && st.BackfilledAt.Valid {
			return
		}
		m.enqueue(job{kind: jobBackfill, installationID: id})
		return
	}
	if p.Repository == nil || p.Repository.Name == "" || p.Repository.Owner.Login == "" {
		return
	}
	m.debounceRepo(job{kind: jobRepo, installationID: id, repo: RepoRef{Owner: p.Repository.Owner.Login, Name: p.Repository.Name}})
}

// debounceRepo enqueues j once the debounce has passed since the first event
// in a burst. Later events in the window are absorbed rather than restarting
// the timer, so steady traffic cannot postpone the sync indefinitely.
func (m *Manager) debounceRepo(j job) {
	m.mu.Lock()
	if m.debouncing[j] {
		m.mu.Unlock()
		return
	}
	m.debouncing[j] = true
	m.mu.Unlock()
	time.AfterFunc(m.debounce, func() {
		m.mu.Lock()
		delete(m.debouncing, j)
		ctx := m.ctx
		m.mu.Unlock()
		if ctx != nil && ctx.Err() != nil {
			return
		}
		m.enqueue(j)
	})
}

// RequestSweepIfStale enqueues a sweep of the workspace's installations when
// its newest row is older than a minute, and reports whether a sync for them
// is queued or running. It is false until Start has run.
func (m *Manager) RequestSweepIfStale(ctx context.Context, workspaceID pgtype.UUID) (pending bool) {
	if !m.Enabled() || !m.isStarted() {
		return false
	}
	ids, ok := m.workspaceInstallations(ctx, workspaceID)
	if !ok {
		return false
	}
	newest, err := m.queries.GetPRHubNewestSync(ctx, workspaceID)
	if err != nil {
		slog.Warn("prhub: newest sync lookup failed", "err", err.Error())
		return m.busy(ids)
	}
	now := m.now()
	if !newest.Valid || now.Sub(newest.Time) > staleAfter {
		for _, id := range ids {
			// An installation with no pull requests writes no rows, so also
			// honour its last full sync to avoid a sweep on every visit.
			if st, err := m.queries.GetPRHubSyncState(ctx, id); err == nil &&
				st.LastFullSyncAt.Valid && now.Sub(st.LastFullSyncAt.Time) <= staleAfter {
				continue
			}
			m.enqueue(job{kind: jobSweep, installationID: id})
		}
	}
	return m.busy(ids)
}

// RequestSweep enqueues a sweep of every installation bound to the workspace
// regardless of staleness, and reports whether a sync for them is queued or
// running. It is false when the manager is disabled or not started.
func (m *Manager) RequestSweep(ctx context.Context, workspaceID pgtype.UUID) (pending bool) {
	if !m.Enabled() || !m.isStarted() {
		return false
	}
	ids, ok := m.workspaceInstallations(ctx, workspaceID)
	if !ok {
		return false
	}
	for _, id := range ids {
		m.enqueue(job{kind: jobSweep, installationID: id})
	}
	return m.busy(ids)
}

func (m *Manager) isStarted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started
}

// workspaceInstallations lists the workspace's GitHub installation ids; ok is
// false when the lookup failed.
func (m *Manager) workspaceInstallations(ctx context.Context, workspaceID pgtype.UUID) (ids []int64, ok bool) {
	installs, err := m.queries.ListGitHubInstallationsByWorkspace(ctx, workspaceID)
	if err != nil {
		slog.Warn("prhub: list installations failed", "err", err.Error())
		return nil, false
	}
	ids = make([]int64, 0, len(installs))
	for _, in := range installs {
		ids = append(ids, in.InstallationID)
	}
	return ids, true
}

// busy reports whether any job or repo sync for the installations is pending.
func (m *Manager) busy(ids []int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, set := range []map[job]bool{m.debouncing, m.queued, m.running} {
		for j := range set {
			if slices.Contains(ids, j.installationID) {
				return true
			}
		}
	}
	for k := range m.syncing {
		if slices.Contains(ids, k.installationID) {
			return true
		}
	}
	return false
}

// enqueueBackfills queues a backfill for every installation not yet backfilled.
func (m *Manager) enqueueBackfills(ctx context.Context) []int64 {
	ids, err := m.queries.ListPRHubUnbackfilledInstallations(ctx)
	if err != nil {
		slog.Warn("prhub: list unbackfilled installations failed", "err", err.Error())
		return nil
	}
	for _, id := range ids {
		m.enqueue(job{kind: jobBackfill, installationID: id})
	}
	return ids
}

// sweepAll backfills installations that still need it (a backfill includes
// the open sync) and sweeps the rest.
func (m *Manager) sweepAll(ctx context.Context) {
	backfilling := m.enqueueBackfills(ctx)
	ids, err := m.queries.ListPRHubInstallations(ctx)
	if err != nil {
		slog.Warn("prhub: list installations failed", "err", err.Error())
		return
	}
	for _, id := range ids {
		if !slices.Contains(backfilling, id) {
			m.enqueue(job{kind: jobSweep, installationID: id})
		}
	}
}

func (m *Manager) sweepInstallation(ctx context.Context, id int64) {
	if m.backingOff(id) {
		return
	}
	repos, err := m.client.InstallationRepos(ctx, id)
	if err != nil {
		m.logRepoListErr(id, err)
		return
	}
	m.closeUnlisted(ctx, id, repos)
	if _, synced := m.syncRepos(ctx, id, repos, time.Time{}); !synced {
		return
	}
	if err := m.queries.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: id, LastFullSyncAt: pgtype.Timestamptz{Time: m.now(), Valid: true},
	}); err != nil {
		slog.Warn("prhub: record sync state failed", "installation_id", id, "err", err.Error())
	}
}

// closeUnlisted closes, in every workspace bound to the installation, the open
// rows of repos the installation no longer lists (removed from the App's repo
// selection, renamed or transferred), and drops their stale marks.
func (m *Manager) closeUnlisted(ctx context.Context, id int64, repos []RepoRef) {
	workspaces, err := m.queries.ListPRHubWorkspacesForInstallation(ctx, id)
	if err != nil {
		slog.Warn("prhub: list workspaces failed", "installation_id", id, "err", err.Error())
		return
	}
	listed := make([]string, 0, len(repos))
	for _, r := range repos {
		listed = append(listed, strings.ToLower(r.String()))
	}
	for _, ws := range workspaces {
		closed, err := m.queries.ClosePRHubPullRequestsOutsideRepos(ctx, db.ClosePRHubPullRequestsOutsideReposParams{
			WorkspaceID: ws, InstallationID: id, Repos: listed,
		})
		if err != nil {
			slog.Warn("prhub: close unlisted repos failed", "installation_id", id, "err", err.Error())
			continue
		}
		m.dropStale(ws, func(r RepoRef) bool { return !slices.Contains(listed, strings.ToLower(r.String())) })
		if len(closed) > 0 && m.onChanged != nil {
			m.onChanged(ctx, ws)
		}
	}
}

// closeInstallation closes every open row synced through a removed
// installation, in every workspace, and drops the stale marks of the repos it
// closed.
func (m *Manager) closeInstallation(ctx context.Context, id int64) {
	rows, err := m.queries.ClosePRHubInstallationPullRequests(ctx, id)
	if err != nil {
		slog.Warn("prhub: close removed installation failed", "installation_id", id, "err", err.Error())
		return
	}
	closed := map[[16]byte][]string{}
	for _, r := range rows {
		closed[r.WorkspaceID.Bytes] = append(closed[r.WorkspaceID.Bytes], strings.ToLower(r.RepoOwner+"/"+r.RepoName))
	}
	for wsBytes, repos := range closed {
		ws := pgtype.UUID{Bytes: wsBytes, Valid: true}
		m.dropStale(ws, func(r RepoRef) bool { return slices.Contains(repos, strings.ToLower(r.String())) })
		if m.onChanged != nil {
			m.onChanged(ctx, ws)
		}
	}
}

// backingOff reports whether sweeps and backfills of the installation should
// wait: it is paused after a rate limit, or its rate budget is low.
func (m *Manager) backingOff(id int64) bool {
	return m.pauseFor(id) > 0 || m.budgetLow(id)
}

// budgetLow reports whether sweeps should wait for the rate budget to refill.
func (m *Manager) budgetLow(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client.RemainingFraction(id) >= lowBudget {
		delete(m.lowSince, id)
		return false
	}
	since, ok := m.lowSince[id]
	if !ok {
		m.lowSince[id] = m.now()
		return true
	}
	if m.now().Sub(since) >= budgetWindow {
		delete(m.lowSince, id)
		return false
	}
	return true
}

func (m *Manager) pauseFor(id int64) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.paused[id]
	if !ok {
		return 0
	}
	if d := until.Sub(m.now()); d > 0 {
		return d
	}
	delete(m.paused, id)
	return 0
}

func (m *Manager) pause(id int64, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if until := m.now().Add(d); until.After(m.paused[id]) {
		m.paused[id] = until
	}
}

func (m *Manager) prune(ctx context.Context) {
	if _, err := m.Prune(ctx, m.now()); err != nil {
		slog.Warn("prhub: prune failed", "err", err.Error())
	}
}

// Prune deletes merged and closed rows that left the retention window.
func (m *Manager) Prune(ctx context.Context, now time.Time) (int64, error) {
	if !m.Enabled() {
		return 0, nil
	}
	return m.queries.PrunePRHubHistory(ctx, pgtype.Timestamptz{Time: now.Add(-retention), Valid: true})
}

// StaleRepos lists, as "owner/name", the workspace's repos whose last sync
// failed.
func (m *Manager) StaleRepos(workspaceID pgtype.UUID) []string {
	if !m.Enabled() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for repo := range m.stale[workspaceID.Bytes] {
		out = append(out, repo.String())
	}
	slices.Sort(out)
	return out
}

// dropStale clears the workspace's stale marks for the repos drop matches.
func (m *Manager) dropStale(workspaceID pgtype.UUID, drop func(RepoRef) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := m.stale[workspaceID.Bytes]
	for repo := range set {
		if drop(repo) {
			delete(set, repo)
		}
	}
	if len(set) == 0 {
		delete(m.stale, workspaceID.Bytes)
	}
}

// recordStale stores the outcome of one workspace's sync per repo.
func (m *Manager) recordStale(workspaceID pgtype.UUID, results map[RepoRef]error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := m.stale[workspaceID.Bytes]
	for repo, err := range results {
		if err == nil {
			delete(set, repo)
			continue
		}
		if set == nil {
			set = map[RepoRef]bool{}
			m.stale[workspaceID.Bytes] = set
		}
		set[repo] = true
	}
	if len(set) == 0 {
		delete(m.stale, workspaceID.Bytes)
	}
}
