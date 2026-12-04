package handler_test

// Generation-pinning acceptance suite for the per-request config-generation
// contract: one request binds one generation for extraction, authorization,
// session policy/tags/name and audit; a stale-triggered refresh that publishes a
// newer generation restarts verification and authorization on it; rejected
// refreshes keep serving the last-good generation and log the reason; tag-read
// transient vs deterministic denials keep their distinct semantics; concurrent
// requests each carry their own generation end to end.
//
// The HTTP-level entry of the same scenarios lives in
// cmd/local/generation_acceptance_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

const (
	genPinRoleA       = "arn:aws:iam::123456789012:role/GenPinA"
	genPinRoleB       = "arn:aws:iam::123456789012:role/GenPinB"
	genPinRoleShared  = "arn:aws:iam::123456789012:role/GenPinShared"
	genPinFragmentURI = "s3://gen-pin/b/m.yaml"
	genPinClaimMarker = "gen-marker-value"
)

// genMarkerKey carries a per-request correlation marker through the consumer ctx.
type genMarkerKey struct{}

func genMarkerFrom(ctx context.Context) string {
	m, _ := ctx.Value(genMarkerKey{}).(string)
	return m
}

// steppingClock advances a synthetic microsecond on every read on top of the
// real clock, so interval due-gates with a tiny interval stay deterministic
// even where the OS monotonic tick is coarse (observed on Windows).
func steppingClock() func() time.Time {
	var n atomic.Int64
	return func() time.Time {
		return time.Now().Add(time.Duration(n.Add(1)) * time.Microsecond)
	}
}

// lockedBuffer is a mutex-protected bytes.Buffer for slog capture.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// genPinGrant is one recorded AssumeRole call with the generation the ctx was pinned to.
type genPinGrant struct {
	marker     string
	generation uint64
	role       string
	session    string
	policy     string
	tags       map[string]string
}

// genPinConsumer records every grant and the config generation its ctx carried.
type genPinConsumer struct {
	mu      sync.Mutex
	grants  []genPinGrant
	tags    map[string]string
	tagsErr error
	allow   bool
}

func (c *genPinConsumer) AssumeRole(ctx context.Context, roleARN, sessionName string, policy *string, _ *int32, tags []ststypes.Tag) (*ststypes.Credentials, error) {
	g := genPinGrant{
		marker:     genMarkerFrom(ctx),
		generation: config.PinnedConfigFromContext(ctx).Generation,
		role:       roleARN,
		session:    sessionName,
		tags:       tagMap(tags),
	}
	if policy != nil {
		g.policy = *policy
	}
	c.mu.Lock()
	c.grants = append(c.grants, g)
	c.mu.Unlock()
	exp := time.Now().Add(time.Hour)
	return &ststypes.Credentials{
		AccessKeyId:     awssdk.String("AKID"),
		SecretAccessKey: awssdk.String("SECRET"),
		SessionToken:    awssdk.String("TOKEN"),
		Expiration:      &exp,
	}, nil
}

func (c *genPinConsumer) AssumeRoleWithWebIdentity(context.Context, string, string, string, *string, int32) (*ststypes.Credentials, error) {
	return nil, errors.New("not implemented")
}

func (c *genPinConsumer) GetS3Object(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}

func (c *genPinConsumer) GetS3ObjectIfChanged(context.Context, string, string, string, string) ([]byte, string, error) {
	return nil, "", errors.New("unused")
}

func (c *genPinConsumer) GetRoleTags(context.Context, string) (map[string]string, error) {
	return c.tags, c.tagsErr
}

func (c *genPinConsumer) IsTargetAccountAllowed(context.Context, string) (bool, error) {
	return c.allow, nil
}

func (c *genPinConsumer) snapshotGrants() []genPinGrant {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]genPinGrant(nil), c.grants...)
}

// genHookExtractor runs onFirst exactly once (the deterministic mid-request
// config swap seam) and otherwise delegates to the fixed claims extractor.
type genHookExtractor struct {
	inner   validator.ClaimsExtractorInterface
	calls   atomic.Int32
	once    sync.Once
	onFirst func()
}

func (e *genHookExtractor) Extract(ctx context.Context, in validator.ExtractionInput) (*types.Claims, error) {
	e.calls.Add(1)
	e.once.Do(func() {
		if e.onFirst != nil {
			e.onFirst()
		}
	})
	return e.inner.Extract(ctx, in)
}

func sinkRecordMaps(t *testing.T, sink *fakeAuditSink) []map[string]any {
	t.Helper()
	sink.mu.Lock()
	raw := append([][]byte(nil), sink.records...)
	sink.mu.Unlock()
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		var m map[string]any
		require.NoError(t, json.Unmarshal(b, &m))
		out = append(out, m)
	}
	return out
}

// reboundProvider builds the stale-mappings provider used by the rebound tests;
// the fragment fetcher's payload/etag pointers are swapped by the hook.
func reboundProvider(t *testing.T, clock *fakeClock, bodyA, etagA, bodyB, etagB string) (*config.Provider, *atomic.Pointer[string], *atomic.Pointer[string]) {
	t.Helper()
	cfg := idpConfig(t, false, "", func(c *config.Config) {
		c.RoleMappings = nil
		c.MappingsFile = genPinFragmentURI
		c.S3ConfigBucketOwner = "123456789012"
		c.ConfigReloadInterval = time.Second
		c.MappingsMaxStale = new(2 * time.Second)
	})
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

const genBodyA = `role_mappings:
  - subject: org/repo
    roles: ["` + genPinRoleA + `"]
    role_session_name: session-gen-a
`

const genBodyB = `role_mappings:
  - subject: org/repo
    roles: ["` + genPinRoleB + `"]
    role_session_name: session-gen-b
`

// TestGenerationPinning_ReboundReauthorizesOnNewGeneration is the deterministic
// form of the task's mid-request replacement scenario: the first extraction runs
// against generation A; the hook ages the mappings past max_stale and swaps the
// remote fragment to generation B (which retires RoleA). The stale gate's
// refresh publishes B and the request restarts extraction+authorization on B,
// so RoleA is denied by B even though A granted it. The audit record and the
// rebound log both name generation B.
func TestGenerationPinning_ReboundReauthorizesOnNewGeneration(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{}
	p, payload, etag := reboundProvider(t, clock, genBodyA, "sha256:gen-a", genBodyB, "sha256:gen-b")

	claims := allowClaims("org/repo")
	hook := &genHookExtractor{inner: &fixedExtractor{claims: claims}}
	hook.onFirst = func() {
		clock.advance(2100 * time.Millisecond)
		b, eb := genBodyB, "sha256:gen-b"
		payload.Store(&b)
		etag.Store(&eb)
	}

	cons := &genPinConsumer{allow: true}
	sink := &fakeAuditSink{}
	var logBuf lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	proc := handler.NewRequestProcessor(p, cons, hook, sink, "test")

	ctx := context.WithValue(context.Background(), genMarkerKey{}, "req-rebound-deny")
	_, err := proc.ProcessRequest(ctx,
		&handler.RequestData{Token: "t", Role: genPinRoleA},
		validator.ExtractionInput{Token: "t"}, "req-rebound-deny", logger)

	require.ErrorIs(t, err, handler.ErrRoleNotPermitted,
		"generation B retires RoleA; the rebound pass must authorize on B, not A")
	assert.Equal(t, int32(2), hook.calls.Load(), "extraction must re-run on the rebound generation")
	assert.Empty(t, cons.snapshotGrants(), "a denied request must never call STS")

	recs := sinkRecordMaps(t, sink)
	require.Len(t, recs, 1, "exactly one terminal audit record")
	rec := recs[0]
	assert.Equal(t, "deny", rec["decision"])
	assert.Equal(t, "authorize", rec["stage"])
	assert.Equal(t, float64(p.Get().Generation), rec["configGeneration"],
		"audit must name the generation that actually denied the request")
	assert.Greater(t, p.Get().Generation, uint64(2), "the rebound refresh must have published a new generation")

	logs := logBuf.String()
	assert.Contains(t, logs, `"eventType":"config.generation.rebound"`)
	assert.Contains(t, logs, `"fromConfigGeneration":2`)
	assert.Contains(t, logs, fmt.Sprintf(`"configGeneration":%d`, p.Get().Generation))
}

// genSharedBodyA/B both grant the SAME role but differ in session name, inline
// policy marker and session-tag keys, so the grant path's generation is
// observable end to end.
func genSharedBodyA() string {
	return `role_mappings:
  - subject: org/repo
    roles: ["` + genPinRoleShared + `"]
    role_session_name: session-gen-a
    session_policy: '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"*"}],"gen":"a"}'
    session_tags:
      gen-a: gen_marker
`
}

func genSharedBodyB() string {
	return `role_mappings:
  - subject: org/repo
    roles: ["` + genPinRoleShared + `"]
    role_session_name: session-gen-b
    session_policy: '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"*"}],"gen":"b"}'
    session_tags:
      gen-b: gen_marker
`
}

// TestGenerationPinning_ReboundGrantUsesNewGenerationPath proves that after a
// rebound to generation B the ACTUAL STS call — session name, session policy
// and session tags — and the audit record all come from B, not the A the first
// extraction saw.
func TestGenerationPinning_ReboundGrantUsesNewGenerationPath(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{}
	bodyA, bodyB := genSharedBodyA(), genSharedBodyB()
	p, payload, etag := reboundProvider(t, clock, bodyA, "sha256:shared-a", bodyB, "sha256:shared-b")

	claims := allowClaims("org/repo")
	claims.Raw["gen_marker"] = genPinClaimMarker
	hook := &genHookExtractor{inner: &fixedExtractor{claims: claims}}
	hook.onFirst = func() {
		clock.advance(2100 * time.Millisecond)
		b, eb := bodyB, "sha256:shared-b"
		payload.Store(&b)
		etag.Store(&eb)
	}

	cons := &genPinConsumer{allow: true}
	sink := &fakeAuditSink{}
	var logBuf lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	proc := handler.NewRequestProcessor(p, cons, hook, sink, "test")

	creds, err := proc.ProcessRequest(context.Background(),
		&handler.RequestData{Token: "t", Role: genPinRoleShared},
		validator.ExtractionInput{Token: "t"}, "req-rebound-allow", logger)
	require.NoError(t, err)
	require.NotNil(t, creds)
	assert.Equal(t, "AKID", *creds.AccessKeyId, "normal credential structure is unchanged")

	assert.Equal(t, int32(2), hook.calls.Load())
	grants := cons.snapshotGrants()
	require.Len(t, grants, 1)
	g := grants[0]
	assert.Equal(t, p.Get().Generation, g.generation, "the STS ctx pin must equal the bound generation")
	assert.Equal(t, "session-gen-b", g.session, "session name must come from the rebound generation")
	assert.Equal(t, genPinRoleShared, g.role)
	assert.Contains(t, g.policy, `"gen":"b"`, "session policy must come from the rebound generation")
	assert.NotContains(t, g.policy, `"gen":"a"`)
	assert.Equal(t, genPinClaimMarker, g.tags["gen-b"], "session tags must come from the rebound generation")
	_, hasTagA := g.tags["gen-a"]
	assert.False(t, hasTagA, "the old generation's tag set must not reach STS")

	recs := sinkRecordMaps(t, sink)
	require.Len(t, recs, 1)
	rec := recs[0]
	assert.Equal(t, "allow", rec["decision"])
	assert.Equal(t, genPinRoleShared, rec["grantedRole"])
	assert.Equal(t, "session-gen-b", rec["sessionName"])
	assert.Equal(t, "mapping", rec["sessionNameSource"])
	assert.Equal(t, "inline", rec["sessionPolicyRef"])
	assert.Equal(t, float64(p.Get().Generation), rec["configGeneration"])
	keys, _ := rec["sessionTagKeys"].([]any)
	assert.Contains(t, keys, "gen-b")

	assert.Contains(t, logBuf.String(), `"eventType":"config.generation.rebound"`)
}

// installCaptureDefault swaps slog.Default to a JSON handler writing to lb and
// restores the previous default on cleanup.
func installCaptureDefault(t *testing.T, lb *lockedBuffer) {
	t.Helper()
	prev := slog.Default()
	logger := slog.New(slog.NewJSONHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// genReloadProvider builds a 1ns-interval overlay provider driven by payload.
func genReloadProvider(t *testing.T, clock func() time.Time, payload *atomic.Pointer[string]) *config.Provider {
	t.Helper()
	cfg := auditTestCfg(t, false, false)
	p := config.NewProvider(cfg, time.Nanosecond, "json", func(context.Context) ([]byte, error) {
		return []byte(*payload.Load()), nil
	}, config.WithClock(clock))
	require.NoError(t, p.Refresh(context.Background()))
	return p
}

func genMappingsJSON(role string) string {
	return fmt.Sprintf(`{"role_mappings":[{"subject":"org/repo","issuer":%q,"roles":[%q]}]}`, testIssuer, role)
}

// TestGenerationPinning_RefreshRejectionKeepsLastGoodAndLogsReason covers A3/A8:
// an invalid replacement is rejected by Validate, the last-good generation
// keeps serving and keeps deciding later requests, the structured reload
// failure line carries the rejection reason AND the retained generation, and a
// subsequent valid replacement still takes effect.
func TestGenerationPinning_RefreshRejectionKeepsLastGoodAndLogsReason(t *testing.T) {
	var logBuf lockedBuffer
	installCaptureDefault(t, &logBuf)

	var payload atomic.Pointer[string]
	v1 := genMappingsJSON(genPinRoleA)
	payload.Store(&v1)
	p := genReloadProvider(t, steppingClock(), &payload)
	lastGoodGen := p.Get().Generation

	cons := mockConsumer(t)
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(p, cons, &fixedExtractor{claims: allowClaims("org/repo")}, sink, "test")

	assume := func(role string) error {
		_, err := proc.ProcessRequest(context.Background(),
			&handler.RequestData{Token: "t", Role: role},
			validator.ExtractionInput{Token: "t"}, "req-reload-reject", slog.Default())
		return err
	}

	require.NoError(t, assume(genPinRoleA), "last-good v1 grants RoleA")
	recs := sinkRecordMaps(t, sink)
	require.Len(t, recs, 1)
	assert.Equal(t, float64(lastGoodGen), recs[0]["configGeneration"])

	// Operator rewrites the object to a universally-matching subject: Validate rejects it.
	broken := `{"role_mappings":[{"subject":".*","issuer":"` + testIssuer + `","roles":["` + genPinRoleA + `"]}]}`
	payload.Store(&broken)

	require.NoError(t, assume(genPinRoleA),
		"a rejected reload must not take the service down; the last-good config keeps serving")
	assert.Equal(t, 2, cons.assumeCalls, "the last-good grant still reaches STS")

	logs := logBuf.String()
	assert.Contains(t, logs, `"eventType":"config.reload.failure"`)
	assert.Contains(t, logs, "too permissive", "the structured failure must carry the rejection reason")
	assert.Contains(t, logs, fmt.Sprintf(`"configGeneration":%d`, lastGoodGen),
		"the failure line must name the last-good generation still being served")

	// The rejected bytes never poisoned authorization: a valid v2 (RoleB only)
	// applies on the next successful refresh and revokes RoleA.
	v2 := genMappingsJSON(genPinRoleB)
	payload.Store(&v2)
	require.ErrorIs(t, assume(genPinRoleA), handler.ErrRoleNotPermitted,
		"a later valid reload must revoke RoleA")
	require.NoError(t, assume(genPinRoleB), "the valid new generation grants RoleB")
}

// TestGenerationPinning_ConcurrentRequestsBindGenerations is the A5 guard:
// many concurrent requests against an oscillating provider each record an audit
// generation that EXACTLY equals the generation the STS call's ctx was pinned
// to, with matching role and session name; both generations are observed.
func TestGenerationPinning_ConcurrentRequestsBindGenerations(t *testing.T) {
	var fetchN atomic.Int64
	bodyA := fmt.Sprintf(`{"role_mappings":[{"subject":"org/repo","roles":[%q],"role_session_name":"sess-concurrent-a","session_tags":{"gen-a":"gen_marker"}}]}`, genPinRoleShared)
	bodyB := fmt.Sprintf(`{"role_mappings":[{"subject":"org/repo","roles":[%q],"role_session_name":"sess-concurrent-b","session_tags":{"gen-b":"gen_marker"}}]}`, genPinRoleShared)

	cfg := auditTestCfg(t, false, false)
	p := config.NewProvider(cfg, time.Nanosecond, "json", func(context.Context) ([]byte, error) {
		// Odd attempts serve A (the initial refresh is attempt 1), even serve B.
		if fetchN.Add(1)%2 == 0 {
			return []byte(bodyB), nil
		}
		return []byte(bodyA), nil
	}, config.WithClock(steppingClock()))
	require.NoError(t, p.Refresh(context.Background()))

	claims := allowClaims("org/repo")
	claims.Raw["gen_marker"] = genPinClaimMarker
	cons := &genPinConsumer{allow: true}
	sink := &fakeAuditSink{}
	proc := handler.NewRequestProcessor(p, cons, &fixedExtractor{claims: claims}, sink, "test")

	const workers, iters = 16, 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				marker := fmt.Sprintf("concurrent-%d-%d", w, i)
				ctx := context.WithValue(context.Background(), genMarkerKey{}, marker)
				_, err := proc.ProcessRequest(ctx,
					&handler.RequestData{Token: "t", Role: genPinRoleShared},
					validator.ExtractionInput{Token: "t"}, marker, noopLogger())
				if err != nil {
					errCh <- fmt.Errorf("%s: %w", marker, err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		assert.NoError(t, err)
	}

	grants := cons.snapshotGrants()
	recs := sinkRecordMaps(t, sink)
	require.Len(t, grants, workers*iters, "every request reaches STS once")
	require.Len(t, recs, workers*iters, "every request leaves one audit record")

	grantsByMarker := make(map[string]genPinGrant, len(grants))
	for _, g := range grants {
		grantsByMarker[g.marker] = g
	}
	recsByID := make(map[string]map[string]any, len(recs))
	for _, r := range recs {
		id, _ := r["requestId"].(string)
		recsByID[id] = r
	}

	seenSessions := map[string]bool{}
	seenGenerations := map[uint64]bool{}
	for marker, g := range grantsByMarker {
		rec := recsByID[marker]
		require.NotNil(t, rec, "audit record for %s", marker)
		assert.Equal(t, "allow", rec["decision"])
		assert.Equal(t, float64(g.generation), rec["configGeneration"],
			"request %s: STS ctx generation and audit generation diverged", marker)
		assert.Equal(t, g.session, rec["sessionName"], "request %s: session name/audit diverged", marker)
		assert.Equal(t, g.role, rec["grantedRole"])
		assert.Equal(t, "mapping", rec["sessionNameSource"])
		seenSessions[g.session] = true
		seenGenerations[g.generation] = true

		switch g.session {
		case "sess-concurrent-a":
			assert.Equal(t, genPinClaimMarker, g.tags["gen-a"])
			_, ok := g.tags["gen-b"]
			assert.False(t, ok)
		case "sess-concurrent-b":
			assert.Equal(t, genPinClaimMarker, g.tags["gen-b"])
			_, ok := g.tags["gen-a"]
			assert.False(t, ok)
		default:
			t.Fatalf("unexpected session name %q for %s", g.session, marker)
		}
	}
	assert.True(t, seenSessions["sess-concurrent-a"] && seenSessions["sess-concurrent-b"],
		"the oscillation must actually drive both generations, got sessions %v", seenSessions)
	assert.GreaterOrEqual(t, len(seenGenerations), 2, "concurrent requests must bind distinct generations")
}

// TestGenerationPinning_TagFailureSemanticsUnchanged locks the A4 contract at
// the generation-pinned pipeline level: a transient tag-read failure maps to
// ErrRoleTagsUnavailable (503) with the transient reason, while a deterministic
// AccessDenied maps to ErrRoleNotPermitted (403) with the plain lookup-failure
// reason — the generation refactor must not flatten the distinction.
func TestGenerationPinning_TagFailureSemanticsUnchanged(t *testing.T) {
	tests := []struct {
		name       string
		tagsErr    error
		wantErr    error
		wantReason string
	}{
		{
			name:       "transient deadline is 503",
			tagsErr:    context.DeadlineExceeded,
			wantErr:    handler.ErrRoleTagsUnavailable,
			wantReason: "tag-auth role tag lookup failed transiently",
		},
		{
			name:       "deterministic access denied is 403",
			tagsErr:    errors.New("AccessDenied: iam:GetRole not allowed"),
			wantErr:    handler.ErrRoleNotPermitted,
			wantReason: "tag-auth role tag lookup failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := baseTagCfg(t)
			claims := &types.Claims{
				Issuer: testIssuer, Subject: "acme/api",
				Repository: "acme/api", RepositoryOwner: "acme", Ref: "refs/heads/main",
				Raw: map[string]any{"repository": "acme/api", "repository_owner": "acme", "ref": "refs/heads/main"},
			}
			cons := &genPinConsumer{allow: true, tagsErr: tt.tagsErr}
			sink := &fakeAuditSink{}
			proc := handler.NewRequestProcessor(config.NewStaticProvider(cfg), cons, &tagModeExtractor{claims}, sink, "test")

			_, err := proc.ProcessRequest(context.Background(),
				&handler.RequestData{Token: "t", Role: "arn:aws:iam::111111111111:role/app"},
				validator.ExtractionInput{Token: "t"}, "req-tag-semantics", noopLogger())
			require.ErrorIs(t, err, tt.wantErr)
			assert.Empty(t, cons.grants, "fail closed: no credentials after a tag lookup failure")

			recs := sinkRecordMaps(t, sink)
			require.Len(t, recs, 1)
			assert.Equal(t, tt.wantReason, recs[0]["reason"])
			assert.Equal(t, "deny", recs[0]["decision"])
			assert.NotZero(t, recs[0]["configGeneration"], "static providers stamp generation 1")
		})
	}
}
