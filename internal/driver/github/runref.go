package github

// Run ref facts (rfc GHA-032, ci.RefFacts): the scale-set job messages don't
// carry the run's git ref, so a cloned volume's refresh rules on refs read
// it from the REST API with the pool's own credentials:
//
//	GET /repos/{o}/{r}/actions/runs/{id}      head_branch, event, head_repository -> ref, fork
//	GET /repos/{o}/{r}/branches/{branch}      protected
//
// GitHub App permissions (repository): Actions: Read, Contents: Read (in
// addition to Organization: Self-hosted runners: Read & write). PAT:
// repo scope (classic) or the same read permissions (fine-grained).
// Called once per finished job that a refresh rule needs it for.

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/bigbadbyte/runbox/internal/ci"
)

var _ ci.RefFacts = (*Pool)(nil)

// RunRef implements ci.RefFacts.
func (p *Pool) RunRef(ctx context.Context, owner, repo, runID string) (ci.RunRef, error) {
	if runID == "" || owner == "" || repo == "" {
		return ci.RunRef{}, errors.New("run ref: no run id or repository")
	}
	a := p.restAPI()
	var run struct {
		HeadBranch     string `json:"head_branch"`
		Event          string `json:"event"`
		HeadRepository struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := a.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(runID)), &run); err != nil {
		return ci.RunRef{}, err
	}
	// unknown head repository (deleted fork, missing field) counts as a
	// fork: a rule admitting same-repo pull requests must never admit it
	fork := run.HeadRepository.FullName == "" || !strings.EqualFold(run.HeadRepository.FullName, run.Repository.FullName)
	out := ci.RunRef{Fork: fork}
	if run.HeadBranch == "" || fork || strings.HasPrefix(run.Event, "pull_request") {
		// a PR's head branch is the contributor's, not a ref of this repo
		return out, nil
	}
	out.Ref = "refs/heads/" + run.HeadBranch
	var br struct {
		Protected bool `json:"protected"`
	}
	err := a.get(ctx, fmt.Sprintf("/repos/%s/%s/branches/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(run.HeadBranch)), &br)
	var nf notFound
	switch {
	case errors.As(err, &nf):
		// a tag push: head_branch is the tag name, there is no such branch
		out.Ref = "refs/tags/" + run.HeadBranch
	case err != nil:
		return ci.RunRef{}, err
	default:
		out.Protected = br.Protected
	}
	return out, nil
}

// restAPI returns the pool's REST client (created once).
func (p *Pool) restAPI() *restClient {
	p.restOnce.Do(func() { p.rest = newRestClient(p.spec) })
	return p.rest
}

// restClient calls the GitHub REST API with the pool's credentials: an
// installation token for an App (minted from its key, cached until close to
// expiry), else the PAT.
type restClient struct {
	base, pat, clientID string
	installation        int64
	key                 *rsa.PrivateKey
	keyErr              error
	hc                  *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func newRestClient(spec ci.PoolSpec) *restClient {
	c := &restClient{base: apiBase(spec.URL), pat: spec.Credentials.Token, clientID: spec.Credentials.AppID,
		installation: spec.Credentials.InstallationID, hc: restHTTP}
	if c.clientID != "" {
		c.key, c.keyErr = jwt.ParseRSAPrivateKeyFromPEM([]byte(spec.Credentials.PrivateKey))
	}
	return c
}

// restHTTP is the REST transport (a variable so tests can use httptest).
var restHTTP = &http.Client{Timeout: 20 * time.Second}

// apiBase: api.github.com for github.com, /api/v3 on GitHub Enterprise Server.
func apiBase(configURL string) string {
	u, err := url.Parse(configURL)
	if err != nil || u.Host == "" {
		return "https://api.github.com"
	}
	h := strings.ToLower(u.Host)
	switch {
	case h == "github.com" || h == "www.github.com":
		return "https://api.github.com"
	case strings.HasSuffix(h, ".ghe.com"):
		return u.Scheme + "://api." + h
	default:
		return u.Scheme + "://" + u.Host + "/api/v3"
	}
}

// notFound is a 404 from the API.
type notFound struct{ path string }

func (e notFound) Error() string { return "not found: " + e.path }

func (c *restClient) get(ctx context.Context, path string, out any) error {
	auth, err := c.auth(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		// also what GitHub answers when the token lacks the permission
		return notFound{path: path + permHint(resp)}
	case resp.StatusCode != http.StatusOK:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s%s", path, resp.Status, strings.TrimSpace(string(b)), permHint(resp))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// permHint names the permission GitHub says the endpoint needs.
func permHint(resp *http.Response) string {
	if p := resp.Header.Get("X-Accepted-GitHub-Permissions"); p != "" {
		return " (needs " + p + ")"
	}
	return ""
}

// auth returns the Authorization header value.
func (c *restClient) auth(ctx context.Context) (string, error) {
	if c.clientID == "" {
		if c.pat == "" {
			return "", errors.New("no credentials for the REST API")
		}
		return "Bearer " + c.pat, nil
	}
	if c.keyErr != nil {
		return "", fmt.Errorf("app private key: %w", c.keyErr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expires) > 5*time.Minute {
		return "Bearer " + c.token, nil
	}
	tok, exp, err := c.installationToken(ctx)
	if err != nil {
		return "", err
	}
	c.token, c.expires = tok, exp
	return "Bearer " + tok, nil
}

// installationToken mints an App JWT and exchanges it for an installation
// token (POST /app/installations/{id}/access_tokens).
func (c *restClient) installationToken(ctx context.Context) (string, time.Time, error) {
	now := time.Now()
	j, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{Issuer: c.clientID,
		IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute))}).SignedString(c.key)
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", c.base, c.installation), nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+j)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", time.Time{}, fmt.Errorf("installation token: %s", resp.Status)
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return "", time.Time{}, err
	}
	return t.Token, t.ExpiresAt, nil
}

// CheckRefAccess verifies the credentials can read run refs (Actions: Read,
// Contents: Read) for owner/repo, so a refresh rule on refs fails at start
// with the missing permission named, not silently at every job end.
func (p *Pool) CheckRefAccess(ctx context.Context, owner, repo string) error {
	a := p.restAPI()
	var runs struct {
		Total int `json:"total_count"`
	}
	if err := a.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs?per_page=1", url.PathEscape(owner), url.PathEscape(repo)), &runs); err != nil {
		return fmt.Errorf("read workflow runs of %s/%s (App permission Actions: Read): %w", owner, repo, err)
	}
	var branches []json.RawMessage
	if err := a.get(ctx, fmt.Sprintf("/repos/%s/%s/branches?per_page=1", url.PathEscape(owner), url.PathEscape(repo)), &branches); err != nil {
		return fmt.Errorf("read branches of %s/%s (App permission Contents: Read): %w", owner, repo, err)
	}
	return nil
}
