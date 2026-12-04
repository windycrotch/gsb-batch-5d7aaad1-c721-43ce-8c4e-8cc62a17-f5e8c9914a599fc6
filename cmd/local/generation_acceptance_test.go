package main

// End-to-end acceptance for config-generation pinning through the LOCAL SERVICE
// ENTRY (cmd/local's net/http mux -> localHandler -> the real API Gateway
// adapter -> handler.RequestProcessor), with fakes standing in for S3/IAM/STS.
// Run: go test ./cmd/local/ -run TestLocalGenerationAcceptance -v
//
// Scenarios (mirrored at processor level in
// internal/handler/generation_pinning_test.go):
//  1. normal grant keeps the credential envelope/structure and records generation
//  2. config replaced mid-request (stale refresh) rebinds verify+authz to the new gen
//  3. rejected refresh logs the reason and the last-good generation keeps serving
//  4. tag-read transient vs deterministic failure keeps 503 vs 403 semantics
//  5. concurrent HTTP requests each correlate their audit generation with the STS ctx pin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/boogy/aws-oidc-warden/internal/handler"
	"github.com/boogy/aws-oidc-warden/internal/types"
	"github.com/boogy/aws-oidc-warden/internal/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const accIssuer = "https://token.actions.githubusercontent.com"

type accLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *accLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *accLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type accAuditSink struct {
	mu      sync.Mutex
	records [][]byte
	writes  int
	buffers int
}

func (s *accAuditSink) WriteRecord(_ context.Context, record []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	s.records = append(s.records, append([]byte(nil), record...))
	return nil
}

func (s *accAuditSink) BufferRecord(record []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buffers++
	s.records = append(s.records, append([]byte(nil), record...))
	return nil
}

func (s *accAuditSink) maps(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	raw := append([][]byte(nil), s.records...)
	s.mu.Unlock()
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		var m map[string]any
		require.NoError(t, json.Unmarshal(b, &m))
		out = append(out, m)
	}
	return out
}

type accGrant struct {
	requestID  string
	generation uint64
	role       string
	session    string
}

type accConsumer struct {
	mu      sync.Mutex
	grants  []accGrant
	tags    map[string]string
	tagsErr error
	allow   bool
}

func (c *accConsumer) AssumeRole(ctx context.Context, roleARN, sessionName string, _ *string, _ *int32, _ []ststypes.Tag) (*ststypes.Credentials, error) {
	g := accGrant{
		requestID:  ctx.Value(handler.RequestIDContextKey).(string),
		generation: config.PinnedConfigFromContext(ctx).Generation,
		role:       roleARN,
		session:    sessionName,
	}
	c.mu.Lock()
	c.grants = append(c.grants, g)
	c.mu.Unlock()
	exp := time.Now().Add(time.Hour)
	return &ststypes.Credentials{
		AccessKeyId:     awssdk.String("AKID-HTTP"),
		SecretAccessKey: awssdk.String("SECRET-HTTP"),
		SessionToken:    awssdk.String("TOKEN-HTTP"),
		Expiration:      &exp,
	}, nil
}

func (c *accConsumer) AssumeRoleWithWebIdentity(context.Context, string, string, string, *string, int32) (*ststypes.Credentials, error) {
	return nil, errors.New("not implemented")
}
func (c *accConsumer) GetS3Object(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}
func (c *accConsumer) GetS3ObjectIfChanged(context.Context, string, string, string, string) ([]byte, string, error) {
	return nil, "", errors.New("unused")
}
func (c *accConsumer) GetRoleTags(context.Context, string) (map[string]string, error) {
	return c.tags, c.tagsErr
}
func (c *accConsumer) IsTargetAccountAllowed(context.Context, string) (bool, error) {
	return c.allow, nil
}

func (c *accConsumer) snapshot() []accGrant {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]accGrant(nil), c.grants...)
}

type accExtractor struct {
	claims  *types.Claims
	calls   atomic.Int32
	once    sync.Once
	onFirst func()
}

func (e *accExtractor) Extract(_ context.Context, _ validator.ExtractionInput) (*types.Claims, error) {
	e.calls.Add(1)
	e.once.Do(func() {
		if e.onFirst != nil {
			e.onFirst()
		}
	})
	return e.claims, nil
}

func accClaims(subject string) *types.Claims {
	return &types.Claims{
		Issuer: accIssuer, Subject: subject,
		Audience:   []string{"sts.amazonaws.com"},
		Repository: subject, Ref: "refs/heads/main", Actor: "octocat",
		Raw: map[string]any{"repository": subject, "ref": "refs/heads/main"},
	}
}

// accClock is the explicit-advance clock used by the mid-request rebound scenario.
type accClock struct{ off atomic.Int64 }

func (c *accClock) now() time.Time {
	return time.Now().Add(time.Duration(c.off.Load()) * time.Millisecond)
}
func (c *accClock) advance(d time.Duration) {
	c.off.Add(int64(d / time.Millisecond))
}

func accSteppingClock() func() time.Time {
	var n atomic.Int64
	return func() time.Time { return time.Now().Add(time.Duration(n.Add(1)) * time.Microsecond) }
}

// startAccServer wires the REAL local mux/adapter around the given components
// and installs a JSON slog default so adapter/provider structured logs land in logWriter.
func startAccServer(t *testing.T, p *config.Provider, cons *accConsumer, sink *accAuditSink, ex validator.ClaimsExtractorInterface, logWriter io.Writer) *httptest.Server {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := handler.NewAwsApiGateway(p, cons, ex, sink)
	mux := newMux(logger, 0, h.Handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func postVerify(t *testing.T, srv *httptest.Server, body string) (int, map[string]any, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/verify", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var env map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &env)
	}
	return resp.StatusCode, env, string(raw)
}

func envString(env map[string]any, key string) string {
	v, _ := env[key].(string)
	return v
}

func accStaticProvider(t *testing.T, mappings []config.RoleMapping) *config.Provider {
	t.Helper()
	cfg := &config.Config{
		Issuers: []config.IssuerConfig{{
			Issuer: accIssuer, Provider: "github", Audiences: []string{"sts.amazonaws.com"},
		}},
		RoleSessionName: "http-default-session",
		Cache:           &config.Cache{TTL: 0},
		RoleMappings:    mappings,
	}
	require.NoError(t, cfg.Validate())
	return config.NewStaticProvider(cfg)
}

func TestLocalGenerationAcceptance_NormalGrantPreservesContract(t *testing.T) {
	const role = "arn:aws:iam::123456789012:role/HttpNormal"
	p := accStaticProvider(t, []config.RoleMapping{{
		Subject: config.Patterns{"org/repo"},
		Roles:   []config.RoleEntry{{Role: role}},
	}})
	sink := &accAuditSink{}
	cons := &accConsumer{allow: true}
	var logs accLockedBuffer
	srv := startAccServer(t, p, cons, sink, &accExtractor{claims: accClaims("org/repo")}, &logs)

	status, env, raw := postVerify(t, srv, `{"token":"t","role":"`+role+`"}`)
	assert.Equal(t, http.StatusOK, status, "body: %s", raw)
	assert.Equal(t, true, env["success"])
	gs := cons.snapshot()
	require.Len(t, gs, 1)
	assert.Equal(t, role, gs[0].role)
	assert.Equal(t, "http-default-session", gs[0].session)

	var data map[string]any
	require.NoError(t, json.Unmarshal(mustJSON(t, env["data"]), &data))
	// The AssumeRole response keeps the STS credential structure the external
	// contract relies on (roleArn/sessionName are audit/IdP-path fields).
	assert.Equal(t, "AKID-HTTP", dataStringCI(data, "accessKeyId"))
	assert.Equal(t, "SECRET-HTTP", dataStringCI(data, "secretAccessKey"))
	assert.Equal(t, "TOKEN-HTTP", dataStringCI(data, "sessionToken"))
	assert.NotEmpty(t, dataStringCI(data, "expiration"))
	assert.NotContains(t, data, "roleArn")
	assert.NotContains(t, data, "sessionName")

	recs := sink.maps(t)
	require.Len(t, recs, 1)
	rec := recs[0]
	assert.Equal(t, "allow", rec["decision"])
	assert.Equal(t, role, rec["grantedRole"])
	assert.Equal(t, "http-default-session", rec["sessionName"])
	assert.Equal(t, "default", rec["sessionNameSource"])
	assert.Equal(t, float64(1), rec["configGeneration"], "static provider stamps generation 1")

	grants := cons.snapshot()
	require.Len(t, grants, 1)
	assert.Equal(t, uint64(1), grants[0].generation)
	assert.Equal(t, rec["requestId"], grants[0].requestID, "consumer ctx request id must match the audit record")
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func dataStringCI(m map[string]any, key string) string {
	for k, v := range m {
		if strings.EqualFold(k, key) {
			s, _ := v.(string)
			return s
		}
	}
	return ""
}

// accReboundProvider builds the stale-fragment provider and returns the swappable pointers.
func accReboundProvider(t *testing.T, clock *accClock, bodyA, etagA, bodyB, etagB string) (*config.Provider, *atomic.Pointer[string], *atomic.Pointer[string]) {
	t.Helper()
	cfg := &config.Config{
		Issuers: []config.IssuerConfig{{
			Issuer: accIssuer, Provider: "github", Audiences: []string{"sts.amazonaws.com"},
		}},
		RoleSessionName:      "http-test",
		Cache:                &config.Cache{TTL: 0},
		RoleMappings:         nil,
		MappingsFile:         "s3://acc-gen/b/m.yaml",
		S3ConfigBucketOwner:  "123456789012",
		ConfigReloadInterval: time.Second,
		MappingsMaxStale:     func() *time.Duration { d := 2 * time.Second; return &d }(),
	}
	require.NoError(t, cfg.Validate())
	var payload, etag atomic.Pointer[string]
	a, ea := bodyA, etagA
	payload.Store(&a)
	etag.Store(&ea)
	fn := func(context.Context, string, string, string) ([]byte, string, error) {
		return []byte(*payload.Load()), *etag.Load(), nil
	}
	p := config.NewProvider(cfg, cfg.ConfigReloadInterval, "", nil,
		config.WithFragmentFetcher(fn), config.WithClock(clock.now))
	require.NoError(t, p.Refresh(context.Background()))
	return p, &payload, &etag
}

const (
	accRoleA = "arn:aws:iam::123456789012:role/HttpReboundA"
	accRoleB = "arn:aws:iam::123456789012:role/HttpReboundB"
)

func accBodyA() string {
	return "role_mappings:\n  - subject: org/repo\n    roles: [\"" + accRoleA + "\"]\n    role_session_name: http-session-a\n"
}
func accBodyB() string {
	return "role_mappings:\n  - subject: org/repo\n    roles: [\"" + accRoleB + "\"]\n    role_session_name: http-session-b\n"
}

func TestLocalGenerationAcceptance_MidRequestReplacementRebinds(t *testing.T) {
	clock := &accClock{}
	bodyA, bodyB := accBodyA(), accBodyB()
	p, payload, etag := accReboundProvider(t, clock, bodyA, "sha256:http-a", bodyB, "sha256:http-b")

	ex := &accExtractor{claims: accClaims("org/repo")}
	ex.onFirst = func() {
		clock.advance(2100 * time.Millisecond)
		b, eb := bodyB, "sha256:http-b"
		payload.Store(&b)
		etag.Store(&eb)
	}
	sink := &accAuditSink{}
	cons := &accConsumer{allow: true}
	var logs accLockedBuffer
	srv := startAccServer(t, p, cons, sink, ex, &logs)

	status, env, raw := postVerify(t, srv, `{"token":"t","role":"`+accRoleA+`"}`)
	assert.Equal(t, http.StatusForbidden, status, "body: %s", raw)
	assert.Equal(t, "permission_denied", envString(env, "errorCode"))
	assert.Empty(t, cons.snapshot(), "the rebounded generation denies RoleA before STS")
	assert.Equal(t, int32(2), ex.calls.Load(), "the HTTP pipeline re-extracts on the new generation")

	recs := sink.maps(t)
	require.Len(t, recs, 1)
	rec := recs[0]
	assert.Equal(t, "deny", rec["decision"])
	assert.Equal(t, "authorize", rec["stage"])
	assert.Equal(t, float64(p.Get().Generation), rec["configGeneration"])
	assert.Contains(t, logs.String(), `"eventType":"config.generation.rebound"`)
}

func TestLocalGenerationAcceptance_RefreshRejectionLogsReasonAndServesLastGood(t *testing.T) {
	var logs accLockedBuffer
	var payload atomic.Pointer[string]
	v1 := `{"role_mappings":[{"subject":"org/repo","issuer":"` + accIssuer + `","roles":["` + accRoleA + `"]}]}`
	payload.Store(&v1)
	cfg := &config.Config{
		Issuers:         []config.IssuerConfig{{Issuer: accIssuer, Provider: "github", Audiences: []string{"sts.amazonaws.com"}}},
		RoleSessionName: "http-reject", Cache: &config.Cache{TTL: 0},
	}
	require.NoError(t, cfg.Validate())
	p := config.NewProvider(cfg, time.Nanosecond, "json", func(context.Context) ([]byte, error) {
		return []byte(*payload.Load()), nil
	}, config.WithClock(accSteppingClock()))
	require.NoError(t, p.Refresh(context.Background()))
	lastGood := p.Get().Generation

	sink := &accAuditSink{}
	cons := &accConsumer{allow: true}
	srv := startAccServer(t, p, cons, sink, &accExtractor{claims: accClaims("org/repo")}, &logs)

	status, _, raw := postVerify(t, srv, `{"token":"t","role":"`+accRoleA+`"}`)
	require.Equal(t, http.StatusOK, status, raw)

	// Bad replacement: universal subject rejected by Validate.
	broken := `{"role_mappings":[{"subject":".*","issuer":"` + accIssuer + `","roles":["` + accRoleA + `"]}]}`
	payload.Store(&broken)
	status, env, raw := postVerify(t, srv, `{"token":"t","role":"`+accRoleA+`"}`)
	assert.Equal(t, http.StatusOK, status, "last-good config keeps serving after a rejected reload: %s", raw)
	assert.Equal(t, true, env["success"])

	logsStr := logs.String()
	assert.Contains(t, logsStr, `"eventType":"config.reload.failure"`)
	assert.Contains(t, logsStr, "too permissive")
	assert.Contains(t, logsStr, fmt.Sprintf(`"configGeneration":%d`, lastGood))

	recs := sink.maps(t)
	require.Len(t, recs, 2)
	assert.Equal(t, float64(lastGood), recs[1]["configGeneration"], "the served request used the retained generation")
	assert.Equal(t, accRoleA, recs[1]["grantedRole"])
	require.Len(t, cons.snapshot(), 2)
}

func TestLocalGenerationAcceptance_TagReadFailureSemanticsOverHTTP(t *testing.T) {
	tests := []struct {
		name       string
		tagsErr    error
		wantStatus int
		wantCode   string
		wantReason string
	}{
		{"transient deadline -> 503", context.DeadlineExceeded, http.StatusServiceUnavailable, "role_tags_unavailable", "tag-auth role tag lookup failed transiently"},
		{"deterministic denied -> 403", errors.New("AccessDenied: iam:GetRole"), http.StatusForbidden, "permission_denied", "tag-auth role tag lookup failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				Issuers:         []config.IssuerConfig{{Issuer: accIssuer, Provider: "github", Audiences: []string{"sts.amazonaws.com"}}},
				RoleSessionName: "http-tag",
				Cache:           &config.Cache{TTL: 0},
				TagAuth:         &config.TagAuth{Enabled: true, TagPrefix: "aow/"},
			}
			require.NoError(t, cfg.Validate())
			p := config.NewStaticProvider(cfg)
			sink := &accAuditSink{}
			cons := &accConsumer{allow: true, tagsErr: tt.tagsErr}
			var logs accLockedBuffer
			srv := startAccServer(t, p, cons, sink, &accExtractor{claims: &types.Claims{
				Issuer: accIssuer, Subject: "acme/api", Repository: "acme/api", Ref: "refs/heads/main",
				Raw: map[string]any{"repository": "acme/api", "ref": "refs/heads/main"},
			}}, &logs)

			const role = "arn:aws:iam::111111111111:role/app"
			status, env, raw := postVerify(t, srv, `{"token":"t","role":"`+role+`"}`)
			assert.Equal(t, tt.wantStatus, status, "body: %s", raw)
			assert.Equal(t, tt.wantCode, envString(env, "errorCode"))
			assert.Empty(t, cons.snapshot())
			recs := sink.maps(t)
			require.Len(t, recs, 1)
			assert.Equal(t, tt.wantReason, recs[0]["reason"])
		})
	}
}

func TestLocalGenerationAcceptance_ConcurrentHTTPRequestsBindGenerations(t *testing.T) {
	const sharedRole = "arn:aws:iam::123456789012:role/HttpConcurrent"
	bodyA := fmt.Sprintf(`{"role_mappings":[{"subject":"org/repo","roles":[%q],"role_session_name":"http-concurrent-a"}]}`, sharedRole)
	bodyB := fmt.Sprintf(`{"role_mappings":[{"subject":"org/repo","roles":[%q],"role_session_name":"http-concurrent-b"}]}`, sharedRole)
	var fetchN atomic.Int64
	cfg := &config.Config{
		Issuers:         []config.IssuerConfig{{Issuer: accIssuer, Provider: "github", Audiences: []string{"sts.amazonaws.com"}}},
		RoleSessionName: "http-concurrent", Cache: &config.Cache{TTL: 0},
	}
	require.NoError(t, cfg.Validate())
	p := config.NewProvider(cfg, time.Nanosecond, "json", func(context.Context) ([]byte, error) {
		if fetchN.Add(1)%2 == 0 {
			return []byte(bodyB), nil
		}
		return []byte(bodyA), nil
	}, config.WithClock(accSteppingClock()))
	require.NoError(t, p.Refresh(context.Background()))

	sink := &accAuditSink{}
	cons := &accConsumer{allow: true}
	var logs accLockedBuffer
	srv := startAccServer(t, p, cons, sink, &accExtractor{claims: accClaims("org/repo")}, &logs)

	const workers, iters = 8, 12
	var wg sync.WaitGroup
	statusCh := make(chan int, workers*iters)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				resp, err := http.Post(srv.URL+"/verify", "application/json",
					strings.NewReader(`{"token":"t","role":"`+sharedRole+`"}`))
				if err != nil {
					statusCh <- -1
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				statusCh <- resp.StatusCode
			}
		}()
	}
	wg.Wait()
	close(statusCh)
	for st := range statusCh {
		assert.Equal(t, http.StatusOK, st)
	}

	grants := cons.snapshot()
	recs := sink.maps(t)
	require.Len(t, grants, workers*iters)
	require.Len(t, recs, workers*iters)

	recByID := make(map[string]map[string]any, len(recs))
	for _, r := range recs {
		recByID[r["requestId"].(string)] = r
	}
	seenSessions := map[string]bool{}
	for _, g := range grants {
		rec := recByID[g.requestID]
		require.NotNil(t, rec, "audit record for request %s", g.requestID)
		assert.Equal(t, "allow", rec["decision"])
		assert.Equal(t, float64(g.generation), rec["configGeneration"])
		assert.Equal(t, g.session, rec["sessionName"])
		seenSessions[g.session] = true
	}
	assert.True(t, seenSessions["http-concurrent-a"] && seenSessions["http-concurrent-b"],
		"both oscillating generations must be served over HTTP, got %v", seenSessions)
}
