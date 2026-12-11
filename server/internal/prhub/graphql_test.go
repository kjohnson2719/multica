package prhub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func readFixture(t *testing.T, name string) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseBatchMapsFields(t *testing.T) {
	api, web := RepoRef{"acme", "api"}, RepoRef{"acme", "web"}
	res := ParseBatch(readFixture(t, "batch_ok.json"), []RepoRef{api, web})

	r0 := res[api]
	if r0.Err != nil {
		t.Fatalf("r0 err: %v", r0.Err)
	}
	if !r0.HasMoreOpen {
		t.Error("HasMoreOpen = false, want true")
	}
	if len(r0.Open) != 1 || len(r0.Recent) != 1 {
		t.Fatalf("open=%d recent=%d, want 1 and 1", len(r0.Open), len(r0.Recent))
	}
	pr := r0.Open[0]
	if pr.Repo != api || pr.Number != 7 || pr.NodeID != "PR_node_1" || pr.Title != "Add pagination" ||
		pr.URL != "https://github.com/acme/api/pull/7" {
		t.Errorf("identity fields wrong: %+v", pr)
	}
	if pr.State != "draft" {
		t.Errorf("State = %q, want draft", pr.State)
	}
	if pr.AuthorLogin != "octocat" || pr.AuthorType != "User" {
		t.Errorf("author = %q/%q", pr.AuthorLogin, pr.AuthorType)
	}
	if pr.HeadRef != "feature/paging" || pr.HeadSHA != "abc123" || pr.BaseRef != "main" {
		t.Errorf("refs wrong: %+v", pr)
	}
	if pr.Additions != 214 || pr.Deletions != 30 || pr.ChangedFiles != 9 {
		t.Errorf("size = %d/%d/%d", pr.Additions, pr.Deletions, pr.ChangedFiles)
	}
	if pr.ReviewDecision != "CHANGES_REQUESTED" {
		t.Errorf("ReviewDecision = %q, want CHANGES_REQUESTED", pr.ReviewDecision)
	}
	if pr.CheckStatus != "FAILURE" || pr.Mergeable != "CONFLICTING" {
		t.Errorf("check/mergeable = %q/%q", pr.CheckStatus, pr.Mergeable)
	}
	wantReq := []ReviewRequest{{Login: "hubot"}, {Team: "acme/frontend"}}
	if len(pr.ReviewRequests) != 2 || pr.ReviewRequests[0] != wantReq[0] || pr.ReviewRequests[1] != wantReq[1] {
		t.Errorf("ReviewRequests = %+v, want %+v", pr.ReviewRequests, wantReq)
	}
	if len(pr.Reviews) != 2 || pr.Reviews[1].Login != "monalisa" || pr.Reviews[1].State != "CHANGES_REQUESTED" ||
		!pr.Reviews[1].SubmittedAt.Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("Reviews = %+v", pr.Reviews)
	}
	// The author's own review is skipped; the first by someone else counts.
	wantFirst := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	if pr.FirstReviewAt == nil || !pr.FirstReviewAt.Equal(wantFirst) {
		t.Errorf("FirstReviewAt = %v, want %v", pr.FirstReviewAt, wantFirst)
	}
	if pr.MergedAt != nil || pr.ClosedAt != nil {
		t.Errorf("open PR has merged/closed times")
	}
	if !pr.CreatedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) ||
		!pr.UpdatedAt.Equal(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("times wrong: %v %v", pr.CreatedAt, pr.UpdatedAt)
	}

	merged := r0.Recent[0]
	if merged.State != "merged" || merged.AuthorType != "Bot" || merged.ReviewDecision != "APPROVED" ||
		merged.CheckStatus != "" || merged.MergedAt == nil || merged.FirstReviewAt != nil {
		t.Errorf("merged PR mapped wrong: %+v", merged)
	}

	if r1 := res[web]; r1.Err != nil || len(r1.Open) != 0 || r1.HasMoreOpen {
		t.Errorf("empty repo result wrong: %+v", r1)
	}
}

func TestParseBatchPartialFailure(t *testing.T) {
	api, web := RepoRef{"acme", "api"}, RepoRef{"acme", "web"}
	res := ParseBatch(readFixture(t, "batch_partial.json"), []RepoRef{api, web})
	if res[api].Err != nil || len(res[api].Open) != 1 {
		t.Fatalf("r0 = %+v, want one PR and no error", res[api])
	}
	if res[web].Err == nil {
		t.Fatal("r1 should carry an error")
	}
}

func TestParseBatchNullAliasAndMalformed(t *testing.T) {
	api := RepoRef{"acme", "api"}
	res := ParseBatch(json.RawMessage(`{"data":{"r0":null}}`), []RepoRef{api})
	if res[api].Err == nil {
		t.Error("null alias should set Err")
	}
	res = ParseBatch(json.RawMessage(`not json`), []RepoRef{api})
	if res[api].Err == nil {
		t.Error("malformed body should set Err")
	}
}

func TestBatchQueryAliasesRepos(t *testing.T) {
	q := BatchQuery([]RepoRef{{"acme", "api"}, {`we"ird`, `na\me`}})
	if !strings.Contains(q, `r0: repository(owner: "acme", name: "api")`) {
		t.Errorf("missing r0 alias in %s", q)
	}
	if !strings.Contains(q, `r1: repository(owner: "we\"ird", name: "na\\me")`) {
		t.Errorf("owner/name not JSON-escaped in %s", q)
	}
	for _, want := range []string{
		"open: pullRequests(first: 25, states: OPEN, orderBy: {field: UPDATED_AT, direction: DESC})",
		"recent: pullRequests(first: 10, states: [MERGED, CLOSED], orderBy: {field: UPDATED_AT, direction: DESC})",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q", want)
		}
	}
}

// graphQLServer serves token minting plus scripted GraphQL responses,
// recording the variables of each request.
func graphQLServer(t *testing.T, respond func(call int) string) (*Client, *[]map[string]any) {
	t.Helper()
	var seen []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/app/installations/") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(tokenJSON("tok")))
			return
		}
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		seen = append(seen, body.Variables)
		_, _ = w.Write([]byte(respond(len(seen) - 1)))
	}))
	t.Cleanup(srv.Close)
	return NewClient("1", testKey(t), srv.URL, srv.Client()), &seen
}

func pageJSON(n, startNum int, hasNext bool, cursor string, updated func(i int) time.Time) string {
	nodes := make([]string, n)
	for i := range nodes {
		nodes[i] = fmt.Sprintf(`{"id":"PR_%d","number":%d,"url":"u","title":"t","state":"OPEN","isDraft":false,`+
			`"createdAt":"2026-01-01T00:00:00Z","updatedAt":%q,"additions":1,"deletions":1,"changedFiles":1,`+
			`"author":{"__typename":"User","login":"octocat"},"headRefName":"h","headRefOid":"s","baseRefName":"main",`+
			`"reviewDecision":null,"reviewRequests":{"nodes":[]},"latestOpinionatedReviews":{"nodes":[]},`+
			`"reviews":{"nodes":[]},"statusCheckRollup":null,"mergeable":"MERGEABLE"}`,
			startNum+i, startNum+i, updated(i).Format(time.RFC3339))
	}
	return fmt.Sprintf(`{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":%t,"endCursor":%q},"nodes":[%s]}}}}`,
		hasNext, cursor, strings.Join(nodes, ","))
}

func TestFetchAllOpenPaginates(t *testing.T) {
	page2 := string(readFixture(t, "repo_page2.json"))
	c, seen := graphQLServer(t, func(call int) string {
		if call == 0 {
			return pageJSON(25, 100, true, "cursor-1", func(int) time.Time { return time.Now() })
		}
		return page2
	})
	prs, err := FetchAllOpen(context.Background(), c, 1, RepoRef{"acme", "api"})
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 28 {
		t.Fatalf("got %d PRs, want 28", len(prs))
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(*seen))
	}
	if (*seen)[0]["owner"] != "acme" || (*seen)[0]["name"] != "api" || (*seen)[0]["after"] != nil {
		t.Errorf("first vars = %v", (*seen)[0])
	}
	if (*seen)[1]["after"] != "cursor-1" {
		t.Errorf("second vars = %v, want after=cursor-1", (*seen)[1])
	}
}

func TestFetchAllOpenPageCap(t *testing.T) {
	c, _ := graphQLServer(t, func(int) string {
		return pageJSON(1, 1, true, "more", func(int) time.Time { return time.Now() })
	})
	if _, err := FetchAllOpen(context.Background(), c, 1, RepoRef{"acme", "api"}); err == nil {
		t.Fatal("expected error when page cap is hit")
	}
}

func TestFetchAllOpenGraphQLError(t *testing.T) {
	c, _ := graphQLServer(t, func(int) string {
		return `{"data":{"repository":null},"errors":[{"message":"nope"}]}`
	})
	if _, err := FetchAllOpen(context.Background(), c, 1, RepoRef{"acme", "api"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestFetchHistoryStopsAtSince(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c, seen := graphQLServer(t, func(call int) string {
		if call == 0 {
			// Three at or after since, then two older, all on one page.
			return pageJSON(5, 1, true, "c1", func(i int) time.Time { return since.Add(time.Duration(2-i) * 24 * time.Hour) })
		}
		t.Error("should not request a page past the cutoff")
		return pageJSON(0, 0, false, "", nil)
	})
	prs, err := FetchHistory(context.Background(), c, 1, RepoRef{"acme", "api"}, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 3 {
		t.Fatalf("got %d PRs, want 3", len(prs))
	}
	if len(*seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(*seen))
	}
}

func TestParseBatchStateFromGraphQLState(t *testing.T) {
	row := func(state string) string {
		return `{"id":"x","number":1,"state":"` + state + `","isDraft":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	}
	body := `{"data":{"r0":{"open":{"pageInfo":{"hasNextPage":false},"nodes":[` + row("OPEN") + `]},` +
		`"recent":{"nodes":[` + row("CLOSED") + `,` + row("MERGED") + `]}}}}`
	api := RepoRef{"acme", "api"}
	res := ParseBatch(json.RawMessage(body), []RepoRef{api})[api]
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := res.Open[0].State; got != "draft" {
		t.Errorf("open draft state = %q, want draft", got)
	}
	if got := res.Recent[0].State; got != "closed" {
		t.Errorf("closed draft state = %q, want closed", got)
	}
	if got := res.Recent[1].State; got != "merged" {
		t.Errorf("merged state = %q, want merged", got)
	}
}

func TestParseBatchNonStringPathFailsAll(t *testing.T) {
	api, web := RepoRef{"acme", "api"}, RepoRef{"acme", "web"}
	empty := `{"open":{"pageInfo":{"hasNextPage":false},"nodes":[]},"recent":{"nodes":[]}}`
	body := `{"data":{"r0":` + empty + `,"r1":` + empty + `},"errors":[{"message":"boom","path":[3]}]}`
	res := ParseBatch(json.RawMessage(body), []RepoRef{api, web})
	if res[api].Err == nil || res[web].Err == nil {
		t.Fatalf("both repos should fail, got %v / %v", res[api].Err, res[web].Err)
	}
}

func TestParseBatchDeepPathFailsOnlyThatRepo(t *testing.T) {
	api, web := RepoRef{"acme", "api"}, RepoRef{"acme", "web"}
	empty := `{"open":{"pageInfo":{"hasNextPage":false},"nodes":[]},"recent":{"nodes":[]}}`
	body := `{"data":{"r0":` + empty + `,"r1":` + empty + `},` +
		`"errors":[{"message":"boom","path":["r0","open","nodes",3,"mergeable"]}]}`
	res := ParseBatch(json.RawMessage(body), []RepoRef{api, web})
	if res[api].Err == nil {
		t.Error("r0 should fail")
	}
	if res[web].Err != nil {
		t.Errorf("r1 should be clean, got %v", res[web].Err)
	}
}

func TestParseBatchNullAuthorReviewCounts(t *testing.T) {
	body := `{"data":{"r0":{"open":{"pageInfo":{"hasNextPage":false},"nodes":[` +
		`{"id":"x","number":1,"state":"OPEN","isDraft":false,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z",` +
		`"author":null,"reviews":{"nodes":[{"submittedAt":"2026-01-02T00:00:00Z","author":null}]}}]},"recent":{"nodes":[]}}}}`
	api := RepoRef{"acme", "api"}
	res := ParseBatch(json.RawMessage(body), []RepoRef{api})[api]
	if res.Err != nil || len(res.Open) != 1 || res.Open[0].FirstReviewAt == nil {
		t.Fatalf("null-author review should count: %+v", res)
	}
}
