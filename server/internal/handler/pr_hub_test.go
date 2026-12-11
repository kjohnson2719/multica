package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/prhub"
)

func TestRequirePRHubReturns404WhenOff(t *testing.T) {
	h := &Handler{}
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true })
	rec := httptest.NewRecorder()
	h.RequirePRHub(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pull-requests", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("flag off: want 404, got %d", rec.Code)
	}
	if called {
		t.Fatal("wrapped handler ran while the flag was off")
	}

	withFeatureFlag(t, h, featureflags.PRHub, true)
	rec = httptest.NewRecorder()
	h.RequirePRHub(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pull-requests", nil))
	if rec.Code != http.StatusOK || !called {
		t.Fatalf("flag on: want handler to run with 200, got %d (called=%v)", rec.Code, called)
	}
}

func TestConfigExposesPRHubFlag(t *testing.T) {
	h := &Handler{}
	rec := httptest.NewRecorder()
	h.GetConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GetConfig: %d %s", rec.Code, rec.Body.String())
	}
	var cfg AppConfig
	if err := json.NewDecoder(rec.Body).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	on, published := cfg.FeatureFlags["pr_hub"]
	if !published || on {
		t.Fatalf("pr_hub: want published as false, got published=%v on=%v", published, on)
	}
}

func TestWebhookPullRequestReviewNotifiesHub(t *testing.T) {
	const secret = "pr-hub-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)

	type call struct {
		event string
		body  string
	}
	var got []call
	prHubNotifyHook = func(_ context.Context, event string, body []byte) {
		got = append(got, call{event, string(body)})
	}
	t.Cleanup(func() { prHubNotifyHook = nil })

	h := &Handler{PRHub: prhub.NewManager(nil, nil, nil)}
	const body = `{"action":"submitted"}`
	post := func() {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request_review")
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		h.HandleGitHubWebhook(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("webhook: want 202, got %d %s", rec.Code, rec.Body.String())
		}
	}

	post()
	if len(got) != 0 {
		t.Fatalf("flag off: hub was notified: %v", got)
	}

	withFeatureFlag(t, h, featureflags.PRHub, true)
	post()
	if len(got) != 1 || got[0] != (call{"pull_request_review", body}) {
		t.Fatalf("flag on: want one pull_request_review delivery with the posted body, got %v", got)
	}
}
