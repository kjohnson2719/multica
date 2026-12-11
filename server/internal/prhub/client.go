package prhub

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

const (
	defaultAPIBase = "https://api.github.com"
	// Renew an installation token this long before it expires.
	tokenRenewSkew = 5 * time.Minute
	reposCacheTTL  = 10 * time.Minute
	maxBody        = 8 << 20
	mintTimeout    = 30 * time.Second
)

var errNotConfigured = errors.New("prhub: GitHub App not configured")

// ErrInstallationGone means GitHub refused to mint a token for the
// installation (removed, suspended or unknown).
var ErrInstallationGone = errors.New("prhub: GitHub installation unavailable")

// RepoRef identifies a repository.
type RepoRef struct{ Owner, Name string }

func (r RepoRef) String() string { return r.Owner + "/" + r.Name }

// RateLimitError signals that GitHub asked us to back off.
type RateLimitError struct{ RetryAfter time.Duration }

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("github rate limited, retry after %s", e.RetryAfter)
}

// Client is a read-only, installation-token-authenticated GitHub client. A nil
// *Client means the feature is disabled.
//
// The App private key and installation tokens are never logged or placed in
// errors.
type Client struct {
	appID      string
	privateKey *rsa.PrivateKey
	apiBase    string
	httpClient *http.Client
	now        func() time.Time

	mu        sync.Mutex
	tokens    map[int64]cachedToken
	repos     map[int64]cachedRepos
	remaining map[int64]rateBudget
	sf        singleflight.Group
}

type cachedToken struct {
	token  string
	expiry time.Time
}

type cachedRepos struct {
	repos   []RepoRef
	fetched time.Time
}

type rateBudget struct{ remaining, limit float64 }

// NewClient builds a client. apiBase defaults to https://api.github.com.
func NewClient(appID string, key *rsa.PrivateKey, apiBase string, hc *http.Client) *Client {
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		appID:      appID,
		privateKey: key,
		apiBase:    strings.TrimRight(apiBase, "/"),
		httpClient: hc,
		now:        time.Now,
		tokens:     map[int64]cachedToken{},
		repos:      map[int64]cachedRepos{},
		remaining:  map[int64]rateBudget{},
	}
}

// NewClientFromEnv reads GITHUB_APP_ID and GITHUB_APP_PRIVATE_KEY. Both unset
// returns (nil, nil); a malformed key returns an error.
func NewClientFromEnv() (*Client, error) {
	appID := strings.TrimSpace(os.Getenv("GITHUB_APP_ID"))
	pemKey := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	if appID == "" || pemKey == "" {
		return nil, nil
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(pemKey))
	if err != nil {
		return nil, fmt.Errorf("parse GITHUB_APP_PRIVATE_KEY: %w", err)
	}
	return NewClient(appID, key, defaultAPIBase, nil), nil
}

// Enabled reports whether the App is configured. A nil client is disabled.
func (c *Client) Enabled() bool { return c != nil && c.privateKey != nil }

func (c *Client) signAppJWT(now time.Time) (string, error) {
	claims := jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": c.appID,
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(c.privateKey)
	if err != nil {
		return "", errors.New("sign App JWT failed")
	}
	return signed, nil
}

func (c *Client) installationToken(ctx context.Context, id int64) (string, error) {
	if tok, ok := c.cachedToken(id); ok {
		return tok, nil
	}
	// The flight is shared by every caller for this installation, so it must
	// not be tied to the first caller's context: mint with a detached context
	// and let each caller stop waiting when its own context ends.
	ch := c.sf.DoChan(strconv.FormatInt(id, 10), func() (any, error) {
		if tok, ok := c.cachedToken(id); ok {
			return tok, nil
		}
		mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mintTimeout)
		defer cancel()
		return c.mintInstallationToken(mintCtx, id)
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// dropToken forgets a cached token that GitHub rejected.
func (c *Client) dropToken(id int64, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tokens[id]; ok && t.token == token {
		delete(c.tokens, id)
	}
}

func (c *Client) cachedToken(id int64) (string, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tokens[id]; ok && now.Add(tokenRenewSkew).Before(t.expiry) {
		return t.token, true
	}
	return "", false
}

// readOnlyPermissions is the request body for every installation token.
const readOnlyPermissions = `{"permissions":{"pull_requests":"read","checks":"read","statuses":"read","metadata":"read"}}`

func (c *Client) mintInstallationToken(ctx context.Context, id int64) (string, error) {
	now := c.now()
	appJWT, err := c.signAppJWT(now)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.apiBase, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(readOnlyPermissions))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+appJWT)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", scrubTransportErr(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if isRateLimited(resp, body) {
		return "", rateLimitFromResponse(resp, c.now())
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%w: token request status %d", ErrInstallationGone, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github installation token: unexpected status %d", resp.StatusCode)
	}
	var parsed struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", errors.New("github installation token: malformed response")
	}
	if parsed.Token == "" {
		return "", errors.New("github installation token: empty token")
	}
	expiry := now.Add(time.Hour)
	if t, err := time.Parse(time.RFC3339, parsed.ExpiresAt); err == nil {
		expiry = t
	}
	c.mu.Lock()
	c.tokens[id] = cachedToken{token: parsed.Token, expiry: expiry}
	c.mu.Unlock()
	return parsed.Token, nil
}

// scrubTransportErr drops the request URL from transport errors.
func scrubTransportErr(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New("github request failed")
}

// do sends an authenticated request and returns the body and headers. A 401
// means the cached token was revoked or expired early: it is dropped and the
// request retried once with a fresh token.
func (c *Client) do(ctx context.Context, id int64, method, path string, payload []byte) ([]byte, http.Header, error) {
	if !c.Enabled() {
		return nil, nil, errNotConfigured
	}
	for attempt := 0; ; attempt++ {
		body, hdr, status, token, err := c.doOnce(ctx, id, method, path, payload)
		if status == http.StatusUnauthorized && attempt == 0 {
			c.dropToken(id, token)
			continue
		}
		return body, hdr, err
	}
}

func (c *Client) doOnce(ctx context.Context, id int64, method, path string, payload []byte) (body []byte, hdr http.Header, status int, token string, err error) {
	token, err = c.installationToken(ctx, id)
	if err != nil {
		return nil, nil, 0, "", err
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, rd)
	if err != nil {
		return nil, nil, 0, token, errors.New("github request: invalid request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, 0, token, scrubTransportErr(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, nil, resp.StatusCode, token, errors.New("github request: failed to read response")
	}
	c.noteRateBudget(id, resp.Header)
	if isRateLimited(resp, body) {
		return nil, nil, resp.StatusCode, token, rateLimitFromResponse(resp, c.now())
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, resp.StatusCode, token, fmt.Errorf("github request: unexpected status %d", resp.StatusCode)
	}
	if len(body) > maxBody {
		return nil, nil, resp.StatusCode, token, errors.New("github request: response exceeds size limit")
	}
	return body, resp.Header, resp.StatusCode, token, nil
}

func (c *Client) noteRateBudget(id int64, h http.Header) {
	rem, err1 := strconv.ParseFloat(h.Get("X-RateLimit-Remaining"), 64)
	lim, err2 := strconv.ParseFloat(h.Get("X-RateLimit-Limit"), 64)
	if err1 != nil || err2 != nil || lim <= 0 {
		return
	}
	c.mu.Lock()
	c.remaining[id] = rateBudget{remaining: rem, limit: lim}
	c.mu.Unlock()
}

// RemainingFraction returns the share of the rate budget left for an
// installation, or 1.0 when no response with both headers has been seen.
func (c *Client) RemainingFraction(installationID int64) float64 {
	if c == nil {
		return 1.0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.remaining[installationID]
	if !ok {
		return 1.0
	}
	f := b.remaining / b.limit
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// GraphQL posts a query and returns the whole response body (data and errors).
func (c *Client) GraphQL(ctx context.Context, installationID int64, query string, vars map[string]any) (json.RawMessage, error) {
	if !c.Enabled() {
		return nil, errNotConfigured
	}
	payload, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, errors.New("github graphql: invalid variables")
	}
	body, _, err := c.do(ctx, installationID, http.MethodPost, "/graphql", payload)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// InstallationRepos lists the repositories the installation can access. The
// result is cached for 10 minutes per installation.
func (c *Client) InstallationRepos(ctx context.Context, installationID int64) ([]RepoRef, error) {
	if !c.Enabled() {
		return nil, errNotConfigured
	}
	c.mu.Lock()
	if e, ok := c.repos[installationID]; ok && c.now().Sub(e.fetched) < reposCacheTTL {
		out := append([]RepoRef(nil), e.repos...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	var all []RepoRef
	for page := 1; ; page++ {
		body, hdr, err := c.do(ctx, installationID, http.MethodGet,
			fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), nil)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, errors.New("github repositories: malformed response")
		}
		for _, r := range parsed.Repositories {
			owner, name, ok := strings.Cut(r.FullName, "/")
			if ok && owner != "" && name != "" {
				all = append(all, RepoRef{Owner: owner, Name: name})
			}
		}
		if !strings.Contains(hdr.Get("Link"), `rel="next"`) || len(parsed.Repositories) == 0 {
			break
		}
	}
	c.mu.Lock()
	c.repos[installationID] = cachedRepos{repos: append([]RepoRef(nil), all...), fetched: c.now()}
	c.mu.Unlock()
	return all, nil
}

func isRateLimited(resp *http.Response, body []byte) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
		return true
	}
	var failure struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	m := strings.ToLower(failure.Message)
	return strings.Contains(m, "secondary rate limit") || strings.Contains(m, "abuse detection")
}

// rateLimitFromResponse prefers Retry-After, then X-RateLimit-Reset, else 60s,
// clamped to [1s, 5m].
func rateLimitFromResponse(resp *http.Response, now time.Time) *RateLimitError {
	wait := time.Minute
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			wait = time.Duration(secs) * time.Second
		}
	} else if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if unix, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			if d := time.Unix(unix, 0).Sub(now); d > 0 {
				wait = d
			}
		}
	}
	if wait < time.Second {
		wait = time.Second
	}
	if wait > 5*time.Minute {
		wait = 5 * time.Minute
	}
	return &RateLimitError{RetryAfter: wait}
}
