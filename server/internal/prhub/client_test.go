package prhub

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestClientMintsReadOnlyTokenOnce(t *testing.T) {
	var mints atomic.Int32
	var gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/42/access_tokens":
			mints.Add(1)
			b, _ := io.ReadAll(r.Body)
			gotBody.Store(string(b))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"tok-secret","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case "/graphql":
			if r.Header.Get("Authorization") != "Bearer tok-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "1000")
			_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient("123", testKey(t), srv.URL, srv.Client())
	if got := c.RemainingFraction(42); got != 1.0 {
		t.Fatalf("unknown remaining fraction = %v, want 1.0", got)
	}
	for i := 0; i < 2; i++ {
		raw, err := c.GraphQL(context.Background(), 42, "query { viewer { login } }", nil)
		if err != nil {
			t.Fatalf("GraphQL: %v", err)
		}
		if !strings.Contains(string(raw), `"ok":true`) {
			t.Fatalf("unexpected body %s", raw)
		}
	}
	if n := mints.Load(); n != 1 {
		t.Fatalf("token requests = %d, want 1", n)
	}
	var body struct {
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(gotBody.Load().(string)), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"pull_requests": "read", "checks": "read", "statuses": "read", "metadata": "read"}
	if len(body.Permissions) != len(want) {
		t.Fatalf("permissions = %v, want %v", body.Permissions, want)
	}
	for k, v := range want {
		if body.Permissions[k] != v {
			t.Fatalf("permissions = %v, want %v", body.Permissions, want)
		}
	}
	if got := c.RemainingFraction(42); got != 0.2 {
		t.Fatalf("remaining fraction = %v, want 0.2", got)
	}
}

func TestClientRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"t","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	_, err := c.GraphQL(context.Background(), 1, "query{}", nil)
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("err = %v, want *RateLimitError", err)
	}
	if rl.RetryAfter != 30*time.Second {
		t.Fatalf("RetryAfter = %v, want 30s", rl.RetryAfter)
	}
}

func TestClientNilIsDisabled(t *testing.T) {
	var c *Client
	if c.Enabled() {
		t.Fatal("nil client reports enabled")
	}
	if _, err := c.GraphQL(context.Background(), 1, "q", nil); err == nil {
		t.Fatal("nil client GraphQL should error")
	}
}

func tokenJSON(token string) string {
	return `{"token":"` + token + `","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
}

func TestClientErrorsDoNotLeakToken(t *testing.T) {
	const token = "tok-very-secret"
	const secret = "s3cr3t-hint-value"
	var failMint atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			if failMint.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("mint failed " + token + " " + secret))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(tokenJSON(token)))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom " + token + " " + secret))
	}))
	defer srv.Close()

	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		msg := err.Error()
		if strings.Contains(msg, token) || strings.Contains(msg, secret) {
			t.Fatalf("%s: error leaks secret: %v", name, err)
		}
		if !strings.Contains(msg, "500") {
			t.Fatalf("%s: error should mention the status: %v", name, err)
		}
	}

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	_, err := c.GraphQL(context.Background(), 1, "query{}", nil)
	check("graphql", err)

	failMint.Store(true)
	c2 := NewClient("1", testKey(t), srv.URL, srv.Client())
	_, err = c2.GraphQL(context.Background(), 2, "query{}", nil)
	check("mint", err)
}

func TestClientCancelledFirstCallerDoesNotFailSecond(t *testing.T) {
	mintStarted := make(chan struct{})
	release := make(chan struct{})
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			if mints.Add(1) == 1 {
				close(mintStarted)
			}
			<-release
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(tokenJSON("t")))
			return
		}
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	ctxA, cancelA := context.WithCancel(context.Background())
	errA := make(chan error, 1)
	go func() {
		_, err := c.GraphQL(ctxA, 1, "query{}", nil)
		errA <- err
	}()
	<-mintStarted

	errB := make(chan error, 1)
	go func() {
		_, err := c.GraphQL(context.Background(), 1, "query{}", nil)
		errB <- err
	}()
	time.Sleep(100 * time.Millisecond) // let B join the flight
	cancelA()
	if err := <-errA; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-errB; err != nil {
		t.Fatalf("second caller failed: %v", err)
	}
	if n := mints.Load(); n != 1 {
		t.Fatalf("mints = %d, want 1", n)
	}
}

func TestClientRetriesOnceAfterRevokedToken(t *testing.T) {
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			n := mints.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(tokenJSON("tok-" + strconv.Itoa(int(n)))))
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
	}))
	defer srv.Close()

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	if _, err := c.GraphQL(context.Background(), 1, "query{}", nil); err != nil {
		t.Fatalf("GraphQL should recover from a revoked token: %v", err)
	}
	if n := mints.Load(); n != 2 {
		t.Fatalf("mints = %d, want 2", n)
	}
	// The fresh token is cached for later calls.
	if _, err := c.GraphQL(context.Background(), 1, "query{}", nil); err != nil {
		t.Fatal(err)
	}
	if n := mints.Load(); n != 2 {
		t.Fatalf("mints after second call = %d, want 2", n)
	}
}

func TestClientPersistent401GivesUpAfterOneRetry(t *testing.T) {
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			mints.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(tokenJSON("t")))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	if _, err := c.GraphQL(context.Background(), 1, "query{}", nil); err == nil {
		t.Fatal("expected error")
	}
	if n := mints.Load(); n != 2 {
		t.Fatalf("mints = %d, want 2", n)
	}
}

func TestClientInstallationGone(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		c := NewClient("1", testKey(t), srv.URL, srv.Client())
		_, err := c.GraphQL(context.Background(), 1, "query{}", nil)
		if !errors.Is(err, ErrInstallationGone) {
			t.Fatalf("status %d: err = %v, want ErrInstallationGone", status, err)
		}
		_, err = c.InstallationRepos(context.Background(), 1)
		if !errors.Is(err, ErrInstallationGone) {
			t.Fatalf("status %d: repos err = %v, want ErrInstallationGone", status, err)
		}
		srv.Close()
	}
}

func TestClientInstallationReposPaginatesAndCaches(t *testing.T) {
	var listCalls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"t","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		if r.URL.Path != "/installation/repositories" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		listCalls.Add(1)
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`{"repositories":[{"full_name":"acme/web"}]}`))
			return
		}
		w.Header().Set("Link", `<`+srvURL+`/installation/repositories?per_page=100&page=2>; rel="next"`)
		_, _ = w.Write([]byte(`{"repositories":[{"full_name":"acme/api"}]}`))
	}))
	defer srv.Close()
	srvURL = srv.URL

	c := NewClient("1", testKey(t), srv.URL, srv.Client())
	for i := 0; i < 2; i++ {
		repos, err := c.InstallationRepos(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(repos) != 2 || repos[0].String() != "acme/api" || repos[1] != (RepoRef{Owner: "acme", Name: "web"}) {
			t.Fatalf("repos = %v", repos)
		}
	}
	if n := listCalls.Load(); n != 2 {
		t.Fatalf("list calls = %d, want 2 (two pages, second lookup cached)", n)
	}
}
