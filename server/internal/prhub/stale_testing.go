package prhub

import "github.com/jackc/pgx/v5/pgtype"

// SetStaleForTesting replaces the workspace's stale repo set. It exists so
// tests outside this package can exercise StaleRepos without driving a failing
// sync; production code never calls it.
func (m *Manager) SetStaleForTesting(workspaceID pgtype.UUID, repos []RepoRef) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(repos) == 0 {
		delete(m.stale, workspaceID.Bytes)
		return
	}
	set := make(map[RepoRef]bool, len(repos))
	for _, r := range repos {
		set[r] = true
	}
	m.stale[workspaceID.Bytes] = set
}
