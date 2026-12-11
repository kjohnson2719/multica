package prhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// SyncRepos reads the repos' open and recently closed pull requests and
// writes them to every workspace bound to the installation, returning each
// repo's error. A repo whose sync is already in flight is left out of the
// result and synced once more when that sync ends. When GitHub reports the
// installation unavailable nothing is written and the result is empty.
func (m *Manager) SyncRepos(ctx context.Context, installationID int64, repos []RepoRef) map[RepoRef]error {
	if !m.Enabled() {
		return nil
	}
	out, _ := m.syncRepos(ctx, installationID, repos, time.Time{})
	return out
}

// Backfill syncs every repository of the installation, including merged and
// closed pull requests inside the retention window, then records the
// installation as backfilled. A repo that fails on its own stays stale for
// ordinary sweeps to retry and does not block the record, as long as at least
// one repo's history pass succeeded. A rate limit, a cancelled context, a repo
// already syncing or every repo failing means the pass did not really run, so
// nothing is recorded and an error is returned; the next tick retries.
func (m *Manager) Backfill(ctx context.Context, installationID int64) error {
	if !m.Enabled() {
		return nil
	}
	repos, err := m.client.InstallationRepos(ctx, installationID)
	if err != nil {
		if errors.Is(err, ErrInstallationGone) {
			m.logRepoListErr(installationID, err)
			return nil
		}
		return err
	}
	now := m.now()
	res, synced := m.syncRepos(ctx, installationID, repos, now.Add(-retention))
	if !synced {
		return nil
	}
	failed := 0
	for _, r := range repos {
		err, ok := res[r]
		if !ok {
			return fmt.Errorf("backfill incomplete: %s: a sync is already in flight", r)
		}
		if err == nil {
			continue
		}
		var rl *RateLimitError
		if errors.As(err, &rl) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("backfill incomplete: %w", err)
		}
		failed++
	}
	if len(repos) > 0 && failed == len(repos) {
		return fmt.Errorf("backfill incomplete: all %d repos failed", failed)
	}
	at := pgtype.Timestamptz{Time: now, Valid: true}
	if err := m.queries.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: installationID, LastFullSyncAt: at, BackfilledAt: at,
	}); err != nil {
		return err
	}
	if failed > 0 {
		slog.Warn("prhub: backfill recorded with failing repos", "installation_id", installationID,
			"failed", failed, "repos", len(repos))
	}
	return nil
}

func (m *Manager) logRepoListErr(installationID int64, err error) {
	if errors.Is(err, ErrInstallationGone) {
		slog.Warn("prhub: installation unavailable, skipping", "installation_id", installationID)
		return
	}
	slog.Warn("prhub: list installation repos failed", "installation_id", installationID, "err", err.Error())
}

// syncRepos fetches the repos and writes them to each bound workspace. With a
// non-zero historySince it also pages merged and closed pull requests updated
// since then. synced is false when nothing was attempted: no workspace is
// bound, or the installation is unavailable.
func (m *Manager) syncRepos(ctx context.Context, installationID int64, repos []RepoRef, historySince time.Time) (out map[RepoRef]error, synced bool) {
	workspaces, err := m.queries.ListPRHubWorkspacesForInstallation(ctx, installationID)
	if err != nil {
		out = make(map[RepoRef]error, len(repos))
		for _, r := range repos {
			out[r] = err
		}
		return out, true
	}
	if len(workspaces) == 0 {
		return map[RepoRef]error{}, false
	}

	claimed := m.claim(installationID, repos)
	defer m.release(installationID, claimed)

	fetched, gone := m.fetch(ctx, installationID, claimed, historySince)
	if gone {
		slog.Warn("prhub: installation unavailable, skipping", "installation_id", installationID)
		return map[RepoRef]error{}, false
	}

	out = make(map[RepoRef]error, len(claimed))
	for _, r := range claimed {
		out[r] = nil
	}
	for _, ws := range workspaces {
		changed := false
		wsErrs := make(map[RepoRef]error, len(claimed))
		for _, r := range claimed {
			res := fetched[r]
			wrote, werr := m.writeRepo(ctx, ws, installationID, r, res)
			changed = changed || wrote
			err := joinErr(res.Err, werr)
			wsErrs[r] = err
			if err != nil && out[r] == nil {
				out[r] = err
			}
		}
		m.recordStale(ws, wsErrs)
		if changed && m.onChanged != nil {
			m.onChanged(ctx, ws)
		}
	}
	return out, true
}

// fetch runs one batch query per ten repos and completes each repo's result.
// gone reports that GitHub refused the installation.
func (m *Manager) fetch(ctx context.Context, installationID int64, repos []RepoRef, historySince time.Time) (out map[RepoRef]RepoResult, gone bool) {
	out = make(map[RepoRef]RepoResult, len(repos))
	// halt is the rate-limit error that stops the remaining calls.
	var halt error
	for start := 0; start < len(repos); start += batchSize {
		batch := repos[start:min(start+batchSize, len(repos))]
		if halt == nil {
			if d := m.pauseFor(installationID); d > 0 {
				halt = &RateLimitError{RetryAfter: d}
			}
		}
		if halt != nil {
			for _, r := range batch {
				out[r] = RepoResult{Err: halt}
			}
			continue
		}
		raw, err := m.client.GraphQL(ctx, installationID, BatchQuery(batch), nil)
		if errors.Is(err, ErrInstallationGone) {
			return nil, true
		}
		if err != nil {
			m.noteRateLimit(installationID, err, &halt)
			for _, r := range batch {
				out[r] = RepoResult{Err: err}
			}
			continue
		}
		parsed := ParseBatch(raw, batch)
		for _, r := range batch {
			res, err := m.complete(ctx, installationID, r, parsed[r], historySince, &halt)
			if errors.Is(err, ErrInstallationGone) {
				return nil, true
			}
			out[r] = res
		}
	}
	return out, false
}

// complete pages the remaining open pull requests and, when asked, history.
// A returned error is ErrInstallationGone, which aborts the whole sync; every
// other failure is recorded in the result's Err.
func (m *Manager) complete(ctx context.Context, installationID int64, repo RepoRef, res RepoResult, historySince time.Time, halt *error) (RepoResult, error) {
	if res.Err != nil {
		return res, nil
	}
	if res.HasMoreOpen {
		if *halt != nil {
			res.Err = *halt
			return res, nil
		}
		all, err := FetchAllOpen(ctx, m.client, installationID, repo)
		if errors.Is(err, ErrInstallationGone) {
			return res, err
		}
		if err != nil {
			m.noteRateLimit(installationID, err, halt)
			res.Err = err
			return res, nil
		}
		res.Open = all
	}
	if historySince.IsZero() {
		return res, nil
	}
	if *halt != nil {
		res.Err = *halt
		return res, nil
	}
	history, err := FetchHistory(ctx, m.client, installationID, repo, historySince)
	if errors.Is(err, ErrInstallationGone) {
		return res, err
	}
	if err != nil {
		m.noteRateLimit(installationID, err, halt)
		res.Err = err
		return res, nil
	}
	seen := make(map[int]bool, len(res.Recent))
	for _, pr := range res.Recent {
		seen[pr.Number] = true
	}
	for _, pr := range history {
		if !seen[pr.Number] {
			res.Recent = append(res.Recent, pr)
		}
	}
	return res, nil
}

func (m *Manager) noteRateLimit(installationID int64, err error, halt *error) {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		m.pause(installationID, rl.RetryAfter)
		*halt = err
	}
}

// writeRepo upserts the repo's pull requests into one workspace. Only after a
// clean fetch are stored open rows that GitHub no longer lists closed. changed
// reports a new row, a content change or a row closed; a refresh that only
// bumps synced_at does not count.
func (m *Manager) writeRepo(ctx context.Context, ws pgtype.UUID, installationID int64, repo RepoRef, res RepoResult) (changed bool, err error) {
	openNow := make(map[int32]bool, len(res.Open))
	for _, list := range [][]PullRequest{res.Open, res.Recent} {
		for _, pr := range list {
			row, err := m.queries.UpsertPRHubPullRequest(ctx, upsertParams(ws, installationID, pr))
			if err != nil {
				return changed, err
			}
			changed = changed || row.Changed
		}
	}
	if res.Err != nil {
		return changed, nil
	}
	for _, pr := range res.Open {
		openNow[int32(pr.Number)] = true
	}
	stored, err := m.queries.ListPRHubOpenNumbersForRepo(ctx, db.ListPRHubOpenNumbersForRepoParams{
		WorkspaceID: ws, RepoOwner: repo.Owner, RepoName: repo.Name,
	})
	if err != nil {
		return changed, err
	}
	var gone []int32
	for _, n := range stored {
		if !openNow[n] {
			gone = append(gone, n)
		}
	}
	if len(gone) == 0 {
		return changed, nil
	}
	if err := m.queries.MarkPRHubPullRequestsGone(ctx, db.MarkPRHubPullRequestsGoneParams{
		WorkspaceID: ws, RepoOwner: repo.Owner, RepoName: repo.Name, Numbers: gone,
	}); err != nil {
		return changed, err
	}
	return true, nil
}

// claim marks the repos as syncing and returns those it got. A repo already
// syncing is flagged to sync again when that sync ends.
func (m *Manager) claim(installationID int64, repos []RepoRef) []RepoRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RepoRef, 0, len(repos))
	seen := make(map[RepoRef]bool, len(repos))
	for _, r := range repos {
		if seen[r] {
			continue
		}
		seen[r] = true
		k := repoKey{installationID: installationID, repo: r}
		if m.syncing[k] {
			m.again[k] = true
			continue
		}
		m.syncing[k] = true
		out = append(out, r)
	}
	return out
}

func (m *Manager) release(installationID int64, repos []RepoRef) {
	m.mu.Lock()
	var redo []RepoRef
	for _, r := range repos {
		k := repoKey{installationID: installationID, repo: r}
		delete(m.syncing, k)
		if m.again[k] {
			delete(m.again, k)
			redo = append(redo, r)
		}
	}
	m.mu.Unlock()
	for _, r := range redo {
		m.enqueue(job{kind: jobRepo, installationID: installationID, repo: r})
	}
}

func joinErr(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return errors.Join(a, b)
	}
}

func upsertParams(ws pgtype.UUID, installationID int64, pr PullRequest) db.UpsertPRHubPullRequestParams {
	return db.UpsertPRHubPullRequestParams{
		WorkspaceID:    ws,
		InstallationID: installationID,
		RepoOwner:      pr.Repo.Owner,
		RepoName:       pr.Repo.Name,
		Number:         int32(pr.Number),
		NodeID:         pr.NodeID,
		Title:          pr.Title,
		Url:            pr.URL,
		State:          pr.State,
		AuthorLogin:    text(pr.AuthorLogin),
		AuthorType:     text(pr.AuthorType),
		HeadRef:        text(pr.HeadRef),
		HeadSha:        text(pr.HeadSHA),
		BaseRef:        text(pr.BaseRef),
		Additions:      int32(pr.Additions),
		Deletions:      int32(pr.Deletions),
		ChangedFiles:   int32(pr.ChangedFiles),
		ReviewDecision: text(pr.ReviewDecision),
		CheckStatus:    text(pr.CheckStatus),
		Mergeable:      text(pr.Mergeable),
		ReviewRequests: jsonArray(pr.ReviewRequests),
		Reviews:        jsonArray(pr.Reviews),
		GhCreatedAt:    timestamp(pr.CreatedAt),
		GhUpdatedAt:    timestamp(pr.UpdatedAt),
		MergedAt:       timestampPtr(pr.MergedAt),
		ClosedAt:       timestampPtr(pr.ClosedAt),
		FirstReviewAt:  timestampPtr(pr.FirstReviewAt),
	}
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func timestamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: !t.IsZero()}
}

func timestampPtr(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return timestamp(*t)
}

// jsonArray encodes a slice as a JSON array, never null.
func jsonArray[T any](v []T) []byte {
	if v == nil {
		v = []T{}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("[]")
	}
	return b
}
