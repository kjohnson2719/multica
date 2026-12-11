package prhub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// maxPages bounds the per-repo pagination loops.
const maxPages = 40

// prFields is the selection set for one pull request.
const prFields = `
    id number url title state isDraft createdAt updatedAt mergedAt closedAt
    additions deletions changedFiles
    author { __typename login }
    headRefName headRefOid baseRefName reviewDecision
    reviewRequests(first: 50) { nodes { requestedReviewer {
        ... on User { login }
        ... on Team { slug organization { login } }
    } } }
    latestOpinionatedReviews(first: 30) { nodes { author { login } state submittedAt } }
    reviews(first: 5) { nodes { submittedAt author { login } } }
    statusCheckRollup { state }
    mergeable
`

// ReviewRequest is a pending review request: a user login, or a team as
// "org/slug".
type ReviewRequest struct {
	Login string `json:"login,omitempty"`
	Team  string `json:"team,omitempty"`
}

// Review is a reviewer's latest opinionated review.
type Review struct {
	Login       string    `json:"login"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// PullRequest is the hub's view of one pull request.
type PullRequest struct {
	Repo           RepoRef
	Number         int
	NodeID         string
	Title          string
	URL            string
	State          string // open | draft | merged | closed
	AuthorLogin    string
	AuthorType     string // User | Bot
	HeadRef        string
	HeadSHA        string
	BaseRef        string
	Additions      int
	Deletions      int
	ChangedFiles   int
	ReviewDecision string
	CheckStatus    string
	Mergeable      string
	ReviewRequests []ReviewRequest
	Reviews        []Review
	CreatedAt      time.Time
	UpdatedAt      time.Time
	MergedAt       *time.Time
	ClosedAt       *time.Time
	FirstReviewAt  *time.Time
}

// RepoResult is the outcome for one repository of a batch.
type RepoResult struct {
	Open, Recent []PullRequest
	HasMoreOpen  bool
	Err          error
}

type rawLogin struct {
	TypeName string `json:"__typename"`
	Login    string `json:"login"`
}

type rawPR struct {
	ID           string     `json:"id"`
	Number       int        `json:"number"`
	URL          string     `json:"url"`
	Title        string     `json:"title"`
	State        string     `json:"state"`
	IsDraft      bool       `json:"isDraft"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	MergedAt     *time.Time `json:"mergedAt"`
	ClosedAt     *time.Time `json:"closedAt"`
	Additions    int        `json:"additions"`
	Deletions    int        `json:"deletions"`
	ChangedFiles int        `json:"changedFiles"`
	Author       *rawLogin  `json:"author"`
	HeadRefName  string     `json:"headRefName"`
	HeadRefOid   string     `json:"headRefOid"`
	BaseRefName  string     `json:"baseRefName"`
	Decision     *string    `json:"reviewDecision"`

	ReviewRequests struct {
		Nodes []*struct {
			RequestedReviewer *struct {
				Login        string `json:"login"`
				Slug         string `json:"slug"`
				Organization *struct {
					Login string `json:"login"`
				} `json:"organization"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`

	LatestOpinionatedReviews struct {
		Nodes []*struct {
			Author      *rawLogin  `json:"author"`
			State       string     `json:"state"`
			SubmittedAt *time.Time `json:"submittedAt"`
		} `json:"nodes"`
	} `json:"latestOpinionatedReviews"`

	Reviews struct {
		Nodes []*struct {
			SubmittedAt *time.Time `json:"submittedAt"`
			Author      *rawLogin  `json:"author"`
		} `json:"nodes"`
	} `json:"reviews"`

	StatusCheckRollup *struct {
		State string `json:"state"`
	} `json:"statusCheckRollup"`
	Mergeable *string `json:"mergeable"`
}

func (r *rawPR) toPullRequest(repo RepoRef) PullRequest {
	pr := PullRequest{
		Repo: repo, Number: r.Number, NodeID: r.ID, Title: r.Title, URL: r.URL,
		State:   strings.ToLower(r.State),
		HeadRef: r.HeadRefName, HeadSHA: r.HeadRefOid, BaseRef: r.BaseRefName,
		Additions: r.Additions, Deletions: r.Deletions, ChangedFiles: r.ChangedFiles,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, MergedAt: r.MergedAt, ClosedAt: r.ClosedAt,
		AuthorType: "User",
	}
	if r.IsDraft && r.State == "OPEN" {
		pr.State = "draft"
	}
	if r.Author != nil {
		pr.AuthorLogin = r.Author.Login
		if r.Author.TypeName == "Bot" {
			pr.AuthorType = "Bot"
		}
	}
	if r.Decision != nil {
		pr.ReviewDecision = *r.Decision
	}
	if r.StatusCheckRollup != nil {
		pr.CheckStatus = r.StatusCheckRollup.State
	}
	if r.Mergeable != nil {
		pr.Mergeable = *r.Mergeable
	}

	for _, n := range r.ReviewRequests.Nodes {
		if n == nil || n.RequestedReviewer == nil {
			continue
		}
		rr := n.RequestedReviewer
		switch {
		case rr.Login != "":
			pr.ReviewRequests = append(pr.ReviewRequests, ReviewRequest{Login: rr.Login})
		case rr.Slug != "" && rr.Organization != nil:
			pr.ReviewRequests = append(pr.ReviewRequests, ReviewRequest{Team: rr.Organization.Login + "/" + rr.Slug})
		}
	}

	states := map[string]bool{}
	for _, n := range r.LatestOpinionatedReviews.Nodes {
		if n == nil {
			continue
		}
		rev := Review{State: n.State}
		if n.Author != nil {
			rev.Login = n.Author.Login
		}
		if n.SubmittedAt != nil {
			rev.SubmittedAt = *n.SubmittedAt
		}
		pr.Reviews = append(pr.Reviews, rev)
		states[n.State] = true
	}
	if pr.ReviewDecision == "" {
		for _, s := range []string{"CHANGES_REQUESTED", "APPROVED"} {
			if states[s] {
				pr.ReviewDecision = s
				break
			}
		}
	}

	// Reviews arrive oldest first; the first by someone other than the author
	// is the first review.
	for _, n := range r.Reviews.Nodes {
		if n == nil || n.SubmittedAt == nil {
			continue
		}
		login := ""
		if n.Author != nil {
			login = n.Author.Login
		}
		if login != "" && login == pr.AuthorLogin {
			continue
		}
		t := *n.SubmittedAt
		pr.FirstReviewAt = &t
		break
	}
	return pr
}

func toPullRequests(repo RepoRef, rows []json.RawMessage) ([]PullRequest, error) {
	out := make([]PullRequest, 0, len(rows))
	for _, row := range rows {
		if string(row) == "null" {
			continue
		}
		var r rawPR
		if err := json.Unmarshal(row, &r); err != nil {
			return nil, errors.New("unexpected GitHub response")
		}
		out = append(out, r.toPullRequest(repo))
	}
	return out, nil
}

type rawConnection struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []json.RawMessage `json:"nodes"`
}

// BatchQuery builds one query that reads the open and recently closed pull
// requests of up to ten repositories, aliased r0, r1, and so on.
func BatchQuery(repos []RepoRef) string {
	var b strings.Builder
	b.WriteString("query {")
	for i, r := range repos {
		owner, _ := json.Marshal(r.Owner)
		name, _ := json.Marshal(r.Name)
		fmt.Fprintf(&b, " r%d: repository(owner: %s, name: %s) {"+
			" open: pullRequests(first: 25, states: OPEN, orderBy: {field: UPDATED_AT, direction: DESC}) {"+
			" pageInfo { hasNextPage } nodes {%s} }"+
			" recent: pullRequests(first: 10, states: [MERGED, CLOSED], orderBy: {field: UPDATED_AT, direction: DESC}) {"+
			" nodes {%s} } }", i, owner, name, prFields, prFields)
	}
	b.WriteString(" }")
	return b.String()
}

type graphQLError struct {
	Message string `json:"message"`
	Path    []any  `json:"path"`
}

// ParseBatch maps a BatchQuery response to per-repo results. A failure
// scoped to one alias, or a null alias, sets Err for that repo only.
func ParseBatch(raw json.RawMessage, repos []RepoRef) map[RepoRef]RepoResult {
	out := make(map[RepoRef]RepoResult, len(repos))
	failAll := func(err error) map[RepoRef]RepoResult {
		for _, r := range repos {
			out[r] = RepoResult{Err: err}
		}
		return out
	}

	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []graphQLError             `json:"errors"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return failAll(errors.New("unexpected GitHub response"))
	}

	// An error is attributed to the repo named by path[0]. Any error under a
	// repo's alias, even a deep field-level one, fails that whole repo rather
	// than returning a partial list. An error with no usable alias fails the
	// whole batch.
	failed := map[string]string{}
	for _, e := range resp.Errors {
		if len(e.Path) == 0 {
			return failAll(fmt.Errorf("github graphql: %s", e.Message))
		}
		alias, ok := e.Path[0].(string)
		if !ok {
			return failAll(fmt.Errorf("github graphql: %s", e.Message))
		}
		failed[alias] = e.Message
	}

	for i, repo := range repos {
		alias := "r" + strconv.Itoa(i)
		if msg, bad := failed[alias]; bad {
			out[repo] = RepoResult{Err: fmt.Errorf("github graphql: %s", msg)}
			continue
		}
		body := resp.Data[alias]
		if len(body) == 0 || string(body) == "null" {
			out[repo] = RepoResult{Err: errors.New("GitHub could not read this repository; check repository access")}
			continue
		}
		var parsed struct {
			Open   *rawConnection `json:"open"`
			Recent *rawConnection `json:"recent"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil || parsed.Open == nil || parsed.Recent == nil {
			out[repo] = RepoResult{Err: errors.New("unexpected GitHub response")}
			continue
		}
		open, err1 := toPullRequests(repo, parsed.Open.Nodes)
		recent, err2 := toPullRequests(repo, parsed.Recent.Nodes)
		if err := errors.Join(err1, err2); err != nil {
			out[repo] = RepoResult{Err: errors.New("unexpected GitHub response")}
			continue
		}
		out[repo] = RepoResult{Open: open, Recent: recent, HasMoreOpen: parsed.Open.PageInfo.HasNextPage}
	}
	return out
}

func pagedQuery(states string) string {
	return `query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: 50, after: $after, states: ` + states +
		`, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {` + prFields + `}
    }
  }
}`
}

// fetchPage runs one page of a single-repo query.
func fetchPage(ctx context.Context, c *Client, installationID int64, query string, repo RepoRef, after *string) (rawConnection, error) {
	vars := map[string]any{"owner": repo.Owner, "name": repo.Name, "after": nil}
	if after != nil {
		vars["after"] = *after
	}
	raw, err := c.GraphQL(ctx, installationID, query, vars)
	if err != nil {
		return rawConnection{}, err
	}
	var resp struct {
		Data struct {
			Repository *struct {
				PullRequests rawConnection `json:"pullRequests"`
			} `json:"repository"`
		} `json:"data"`
		Errors []graphQLError `json:"errors"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return rawConnection{}, errors.New("unexpected GitHub response")
	}
	if len(resp.Errors) > 0 {
		return rawConnection{}, fmt.Errorf("github graphql: %s", resp.Errors[0].Message)
	}
	if resp.Data.Repository == nil {
		return rawConnection{}, errors.New("GitHub could not read this repository; check repository access")
	}
	return resp.Data.Repository.PullRequests, nil
}

// FetchAllOpen pages through every open pull request of a repository.
func FetchAllOpen(ctx context.Context, c *Client, installationID int64, repo RepoRef) ([]PullRequest, error) {
	query := pagedQuery("OPEN")
	var all []PullRequest
	var after *string
	for page := 0; page < maxPages; page++ {
		conn, err := fetchPage(ctx, c, installationID, query, repo, after)
		if err != nil {
			return nil, err
		}
		prs, err := toPullRequests(repo, conn.Nodes)
		if err != nil {
			return nil, err
		}
		all = append(all, prs...)
		if !conn.PageInfo.HasNextPage {
			return all, nil
		}
		cursor := conn.PageInfo.EndCursor
		after = &cursor
	}
	return nil, fmt.Errorf("github graphql: %s has more than %d pages of open pull requests", repo, maxPages)
}

// FetchHistory pages merged and closed pull requests, newest update first,
// until a page reaches rows updated before since. Older rows are dropped.
func FetchHistory(ctx context.Context, c *Client, installationID int64, repo RepoRef, since time.Time) ([]PullRequest, error) {
	query := pagedQuery("[MERGED, CLOSED]")
	var all []PullRequest
	var after *string
	for page := 0; page < maxPages; page++ {
		conn, err := fetchPage(ctx, c, installationID, query, repo, after)
		if err != nil {
			return nil, err
		}
		prs, err := toPullRequests(repo, conn.Nodes)
		if err != nil {
			return nil, err
		}
		reachedCutoff := false
		for _, pr := range prs {
			if pr.UpdatedAt.Before(since) {
				reachedCutoff = true
				continue
			}
			all = append(all, pr)
		}
		if reachedCutoff || !conn.PageInfo.HasNextPage {
			return all, nil
		}
		cursor := conn.PageInfo.EndCursor
		after = &cursor
	}
	return nil, fmt.Errorf("github graphql: %s has more than %d pages of history", repo, maxPages)
}
