package web

// Аутентификация и завершение сессии: сквозные HTTP-тесты через реальный
// Gin-роутер, реальный *exam.Exam (JWT + MasterKey-криптография) и реальный
// Redis-клиент go-redis против in-process miniredis (RESP-сервер).
//
// Покрываются:
//   - основной путь: login → защищённый эндпоинт на двух «инстансах» →
//     logout (может попасть на любой инстанс) → старый access-token отклонён
//     на обоих инстансах, Redis-ключи session/masterkey/blacklist очищены;
//   - различия TTL: AccessTokenTTL (30m) / RefreshTokenTTL (7d) /
//     MasterKeyRedisTTL (24h) не выравниваются;
//   - failure-path: Redis недоступен → login успешен с явным сигналом
//     cache_mode=local / redis_degraded=true; logout чистит локальный кэш
//     и инвалидирует токен этого инстанса; после восстановления Redis новый
//     login снова пишет shared-кэш, а старый degraded-токен отклоняется;
//   - полное отсутствие Redis (nil-клиент) — тот же local-only контракт;
//   - конкурентные logout + доступ к защищённому эндпоинту: после успешного
//     logout ни один запрос, инициированный после завершения logout, не
//     получает 200; гонки проверяются `go test -race`.
//
// Внешние реальные凭据/сервисы не используются: Redis — miniredis в процессе,
// пароль шифруется локально совместимым с сервером CryptoJS-AES-CBC хелпером.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"air_orchestrator/internal/config"
	"air_orchestrator/internal/domain/state"
	rediscache "air_orchestrator/internal/infrastructure/redis"
	exam "air_orchestrator/internal/infrastructure/security"
	authuc "air_orchestrator/internal/usecase/auth"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

const (
	sessTestPassword = "SessionTest#2026!Strong"
	sessTestEmail    = "session-e2e@example.test"
)

// ─── Заглушка AuthUC: HTTP-слой проверяется с реальным Exam, а БД-часть
// аутентификации подменяется детерминированным результатом. ─────────────────

type sessStubAuthUC struct {
	uid      uint64
	loadMKFn func(userID uint64, password string) (bool, error)
}

func (s *sessStubAuthUC) CheckEmail(string) (uint64, string, error) { return s.uid, "", nil }
func (s *sessStubAuthUC) Register(authuc.RegisterInput) (*authuc.RegisterResult, error) {
	return &authuc.RegisterResult{UserID: s.uid}, nil
}
func (s *sessStubAuthUC) Authenticate(_ context.Context, in authuc.LoginInput) (*authuc.LoginResult, error) {
	// Реальный AuthUseCase.Authenticate возвращает расшифрованный пароль
	// в LoginResult.Password — Login использует его для LoadMasterKey.
	return &authuc.LoginResult{UserID: s.uid, Confirmed: true, Password: in.Password}, nil
}
func (s *sessStubAuthUC) MigrateLegacyUser(uint64, string, string) error { return nil }
func (s *sessStubAuthUC) LoadMasterKeyIfExists(userID uint64, password string) (bool, error) {
	if s.loadMKFn == nil {
		return false, nil
	}
	return s.loadMKFn(userID, password)
}
func (s *sessStubAuthUC) RequestPasswordReset(string) (string, bool, error)     { return "", false, nil }
func (s *sessStubAuthUC) ResetPassword(uint64, authuc.ResetPasswordInput) error { return nil }
func (s *sessStubAuthUC) ConfirmEmail(string) (uint64, string, error)           { return s.uid, "", nil }

// ─── In-memory AppConfig с общим хранилищем ключей между «инстансами»,
// чтобы все Exam подписывали/проверяли JWT одним sessionKey. ────────────────

type sessMemAppConfig struct {
	mu sync.Mutex
	m  map[string]string
}

func (c *sessMemAppConfig) SetAppConfig(_ context.Context, key, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = value
	return nil
}

func (c *sessMemAppConfig) GetAppConfig(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[key], nil
}

func (c *sessMemAppConfig) GetAllAppConfig(_ context.Context) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.m))
	for k, v := range c.m {
		out[k] = v
	}
	return out, nil
}

// ─── Fault-инжектирующая обёртка над реальным RedisClient. ───────────────

var errSessGateDown = errors.New("sessFaultGate: redis simulated unavailable")

type sessFaultGate struct {
	inner       exam.RedisClient
	down        atomic.Bool
	delay       time.Duration
	sessionGets atomic.Int64
	sessionDels atomic.Int64
}

func (g *sessFaultGate) delaySession(key string) {
	if g.delay > 0 && strings.HasPrefix(key, "session:active:") {
		time.Sleep(g.delay)
	}
}

func (g *sessFaultGate) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if g.down.Load() {
		return errSessGateDown
	}
	return g.inner.Set(ctx, key, value, ttl)
}

func (g *sessFaultGate) Expire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if g.down.Load() {
		return false, errSessGateDown
	}
	return g.inner.Expire(ctx, key, ttl)
}

func (g *sessFaultGate) Get(ctx context.Context, key string) ([]byte, error) {
	if g.down.Load() {
		return nil, errSessGateDown
	}
	if strings.HasPrefix(key, "session:active:") {
		g.sessionGets.Add(1)
		g.delaySession(key)
	}
	return g.inner.Get(ctx, key)
}

func (g *sessFaultGate) Keys(ctx context.Context, pattern string) ([]string, error) {
	if g.down.Load() {
		return nil, errSessGateDown
	}
	return g.inner.Keys(ctx, pattern)
}

func (g *sessFaultGate) Del(ctx context.Context, key string) error {
	if g.down.Load() {
		return errSessGateDown
	}
	if strings.HasPrefix(key, "session:active:") {
		g.sessionDels.Add(1)
		g.delaySession(key)
	}
	return g.inner.Del(ctx, key)
}

func (g *sessFaultGate) Close() error { return g.inner.Close() }

// ─── Кластер из N HTTP-инстансов, разделяющих один miniredis. ─────────────

type sessClusterOpts struct {
	instances int
	noRedis   bool
	gateDown  bool
	gateDelay time.Duration
}

type sessCluster struct {
	t        *testing.T
	uid      uint64
	mr       *miniredis.Miniredis
	rds      *goredis.Client
	cfg      *sessMemAppConfig
	client   *http.Client
	baseURLs []string
	webs     []*Web
	exams    []*exam.Exam
	stubs    []*sessStubAuthUC
	gates    []*sessFaultGate
	mkEnc    string
	mkSalt   string
}

func newSessCluster(t *testing.T, uid uint64, opts sessClusterOpts) *sessCluster {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("DEVELOPMENT", "true")

	oldMaster := state.MasterKey
	state.MasterKey = []byte("http-session-e2e-app-master-key")
	t.Cleanup(func() { state.MasterKey = oldMaster })

	c := &sessCluster{
		t:      t,
		uid:    uid,
		cfg:    &sessMemAppConfig{m: make(map[string]string)},
		client: &http.Client{Timeout: 20 * time.Second},
	}

	if !opts.noRedis {
		mr, err := miniredis.Run()
		if err != nil {
			t.Fatalf("miniredis.Run: %v", err)
		}
		c.mr = mr
		t.Cleanup(mr.Close)

		c.rds = goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = c.rds.Close() })
	}

	for i := 0; i < opts.instances; i++ {
		x := exam.New()
		if err := x.LoadOrInitKey(context.Background(), c.cfg); err != nil {
			t.Fatalf("exam.LoadOrInitKey: %v", err)
		}

		if !opts.noRedis {
			rcli, err := rediscache.New(context.Background(), c.mr.Addr(), "", 0)
			if err != nil {
				t.Fatalf("redis.New(%s): %v", c.mr.Addr(), err)
			}
			var injected exam.RedisClient = rcli
			if opts.gateDown || opts.gateDelay > 0 {
				gate := &sessFaultGate{inner: rcli, delay: opts.gateDelay}
				if opts.gateDown {
					gate.down.Store(true)
				}
				c.gates = append(c.gates, gate)
				injected = gate
			}
			x.SetRedisClient(injected)
		}

		st := &sessStubAuthUC{uid: uid}
		w := &Web{
			ctx:    context.Background(),
			exam:   x,
			authUC: st,
			limiters: make(map[uint64]*struct {
				l    *rate.Limiter
				seen time.Time
			}),
		}

		r := gin.New()
		r.POST("/v1/auth/session-key", w.GetAuthKey)
		r.POST("/v1/auth/login", w.Login)
		r.POST("/v1/auth/logout", w.Logout)
		r.GET("/v1/auth/token/refresh", w.RefreshToken)
		r.GET("/v1/test/protected", w.authAllowMiddleware(), c.protectedHandler(w))

		srv := httptest.NewServer(r)
		t.Cleanup(srv.Close)

		c.baseURLs = append(c.baseURLs, srv.URL)
		c.webs = append(c.webs, w)
		c.exams = append(c.exams, x)
		c.stubs = append(c.stubs, st)
	}
	return c
}

func (c *sessCluster) protectedHandler(w *Web) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		uid, ok := getUserID(ctx)
		if !ok {
			return
		}
		mk, mkOK := w.exam.GetMasterKey(uid)
		ctx.JSON(http.StatusOK, gin.H{
			"ok":        true,
			"user":      uid,
			"mk_cached": mkOK,
			"mk_head":   strconv.FormatUint(uint64(mk[0])<<8|uint64(mk[1]), 16),
		})
	}
}

// seedMasterKey создаёт MasterKey пользователя (как WS CreateMasterKey) и
// настраивает все заглушки AuthUC так, чтобы LoadMasterKeyIfExists делегировал
// реальному Exam.LoadMasterKey с тем же wrapped-материалом из «БД».
func (c *sessCluster) seedMasterKey(password string) {
	c.t.Helper()
	_, encMK, wrapSalt, err := c.exams[0].GenerateAndWrapMasterKey(c.uid, password)
	if err != nil {
		c.t.Fatalf("GenerateAndWrapMasterKey: %v", err)
	}
	c.mkEnc, c.mkSalt = encMK, wrapSalt
	for i, st := range c.stubs {
		x := c.exams[i]
		st.loadMKFn = func(userID uint64, pw string) (bool, error) {
			if loadErr := x.LoadMasterKey(userID, pw, c.mkEnc, c.mkSalt); loadErr != nil {
				return true, loadErr
			}
			return true, nil
		}
	}
}

// unlimitReplace подменяет rate-limiter для respID на безлимитный, чтобы
// конкурентные запросы с одним токеном не получали 429 (лимитер — отдельная
// механика, не предмет этого теста).
func (c *sessCluster) unlimitReplace(respID uint64) {
	for _, w := range c.webs {
		w.limiterMu.Lock()
		w.limiters[respID] = &struct {
			l    *rate.Limiter
			seen time.Time
		}{l: rate.NewLimiter(rate.Inf, 1<<30)}
		w.limiterMu.Unlock()
	}
}

func (c *sessCluster) doRaw(method, url, token, cookie string, payload any) (int, []byte, http.Header, error) {
	var reader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, resp.Header, err
	}
	return resp.StatusCode, data, resp.Header, nil
}

func (c *sessCluster) do(t *testing.T, method, url, token, cookie string, payload any) (int, []byte, http.Header) {
	t.Helper()
	st, body, hdr, err := c.doRaw(method, url, token, cookie, payload)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, url, err)
	}
	return st, body, hdr
}

type sessLoginOutcome struct {
	Status        int
	Token         string
	Refresh       string
	Master        bool
	RedisDegraded bool
	Degraded      bool
	SharedCache   bool
	CacheMode     string
	Body          string
}

func (c *sessCluster) login(t *testing.T, instance int, respID uint64) sessLoginOutcome {
	t.Helper()
	base := c.baseURLs[instance]

	st, body, _ := c.do(t, http.MethodPost, base+"/v1/auth/session-key", "", "",
		map[string]any{"a": respID})
	if st != http.StatusOK {
		t.Fatalf("session-key: status=%d body=%s", st, string(body))
	}
	var keyResp struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &keyResp); err != nil || keyResp.Key == "" {
		t.Fatalf("session-key bad response: %s err=%v", string(body), err)
	}
	encPass := encryptSessPassword(keyResp.Key, sessTestPassword)

	st, body, hdr := c.do(t, http.MethodPost, base+"/v1/auth/login", "", "",
		map[string]any{"a": respID, "b": sessTestEmail, "c": encPass, "d": true})

	out := sessLoginOutcome{Status: st, Body: string(body)}
	if st != http.StatusOK {
		return out
	}
	var lr struct {
		Token         string `json:"token"`
		Master        bool   `json:"master"`
		RedisDegraded bool   `json:"redis_degraded"`
		Degraded      bool   `json:"degraded"`
		SharedCache   bool   `json:"shared_cache"`
		CacheMode     string `json:"cache_mode"`
	}
	if err := json.Unmarshal(body, &lr); err != nil {
		t.Fatalf("login JSON: %v body=%s", err, string(body))
	}
	out.Token = lr.Token
	out.Master = lr.Master
	out.RedisDegraded = lr.RedisDegraded
	out.Degraded = lr.Degraded
	out.SharedCache = lr.SharedCache
	out.CacheMode = lr.CacheMode
	out.Refresh = sessCookieValue(hdr, "MarusiaRefreshToken")
	return out
}

type sessProtectedResp struct {
	OK       bool   `json:"ok"`
	User     uint64 `json:"user"`
	MKCached bool   `json:"mk_cached"`
}

func (c *sessCluster) protected(t *testing.T, instance int, token, cookie string) (int, sessProtectedResp) {
	t.Helper()
	st, body, _ := c.do(t, http.MethodGet, c.baseURLs[instance]+"/v1/test/protected", token, cookie, nil)
	var pr sessProtectedResp
	_ = json.Unmarshal(body, &pr)
	return st, pr
}

type sessLogoutResp struct {
	Status            string `json:"status"`
	SessionTerminated bool   `json:"session_terminated"`
	RedisDegraded     bool   `json:"redis_degraded"`
	Degraded          bool   `json:"degraded"`
	SharedCache       bool   `json:"shared_cache"`
	CacheMode         string `json:"cache_mode"`
}

// logoutBody отправляет logout с токеном в JSON-теле (без Authorization
// заголовка и cookie) — проверка поддержки body-borne token.
func (c *sessCluster) logoutBody(t *testing.T, instance int, token string) (int, sessLogoutResp) {
	t.Helper()
	st, body, _ := c.do(t, http.MethodPost, c.baseURLs[instance]+"/v1/auth/logout", "", "",
		map[string]string{"token": token})
	var lr sessLogoutResp
	_ = json.Unmarshal(body, &lr)
	return st, lr
}

func (c *sessCluster) logout(t *testing.T, instance int, token, refresh string) (int, sessLogoutResp) {
	t.Helper()
	cookie := ""
	if refresh != "" {
		cookie = "MarusiaRefreshToken=" + refresh
	}
	st, body, _ := c.do(t, http.MethodPost, c.baseURLs[instance]+"/v1/auth/logout", token, cookie, map[string]struct{}{})
	var lr sessLogoutResp
	_ = json.Unmarshal(body, &lr)
	return st, lr
}

func (c *sessCluster) redisKey(key string) string {
	switch key {
	case "mk":
		return "masterkey:" + strconv.FormatUint(c.uid, 10)
	case "session":
		return "session:active:" + strconv.FormatUint(c.uid, 10)
	default:
		return key
	}
}

func (c *sessCluster) redisExists(key string) bool {
	if c.rds == nil {
		return false
	}
	n, err := c.rds.Exists(context.Background(), key).Result()
	return err == nil && n > 0
}

func (c *sessCluster) redisString(t *testing.T, key string) (string, bool) {
	t.Helper()
	v, err := c.rds.Get(context.Background(), key).Result()
	if errors.Is(err, goredis.Nil) {
		return "", false
	}
	if err != nil {
		t.Fatalf("redis GET %s: %v", key, err)
	}
	return v, true
}

func (c *sessCluster) redisTTL(t *testing.T, key string) time.Duration {
	t.Helper()
	d, err := c.rds.TTL(context.Background(), key).Result()
	if err != nil {
		t.Fatalf("redis TTL %s: %v", key, err)
	}
	return d
}

func sessCookieValue(h http.Header, name string) string {
	for _, setCookie := range h.Values("Set-Cookie") {
		for _, part := range strings.Split(setCookie, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, name+"=") {
				return strings.TrimPrefix(part, name+"=")
			}
		}
	}
	return ""
}

func sessJWTSID(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("malformed JWT: %q", token)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.StdEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatalf("decode JWT payload: %v", err)
		}
	}
	var claims struct {
		SID  string `json:"sid"`
		User uint64 `json:"user"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}
	return claims.SID
}

// encryptSessPassword воспроизводит CryptoJS AES-CBC + OpenSSL KDF (MD5),
// который серверный exam.DecryptPassword ожидает от клиента.
func encryptSessPassword(passphrase, plaintext string) string {
	salt := make([]byte, 8)
	if _, err := crand.Read(salt); err != nil {
		panic(err)
	}
	key, iv := sessDeriveKeyIV([]byte(passphrase), salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	pad := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := make([]byte, len(plaintext)+pad)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	out := make([]byte, 0, 16+len(ciphertext))
	out = append(out, "Salted__"...)
	out = append(out, salt...)
	out = append(out, ciphertext...)
	return base64.StdEncoding.EncodeToString(out)
}

func sessDeriveKeyIV(password, salt []byte) (key, iv []byte) {
	var result []byte
	data := append(append([]byte{}, password...), salt...)
	for len(result) < 48 {
		h := md5.Sum(data)
		result = append(result, h[:]...)
		data = append(append(h[:], password...), salt...)
	}
	return result[:32], result[32:48]
}

// ─── Тест 1: основной путь через реальный HTTP и два инстанса. ─────────────

func TestHTTPLogoutTerminatesSessionAcrossInstances(t *testing.T) {
	const uid uint64 = 700100000001
	const respID uint64 = 910001

	c := newSessCluster(t, uid, sessClusterOpts{instances: 2})
	c.seedMasterKey(sessTestPassword)

	li := c.login(t, 0, respID)
	if li.Status != http.StatusOK {
		t.Fatalf("login status=%d body=%s", li.Status, li.Body)
	}
	if li.Token == "" || li.Refresh == "" {
		t.Fatalf("login must return access token and refresh cookie: %+v", li)
	}
	if li.RedisDegraded || !li.SharedCache || li.CacheMode != "shared" {
		t.Fatalf("healthy Redis login must signal shared mode, got %+v", li)
	}
	if !li.Master {
		t.Fatal("login must report master=true after MK load")
	}
	c.unlimitReplace(respID)

	sid := sessJWTSID(t, li.Token)
	if sid == "" {
		t.Fatal("access token must carry session sid")
	}
	if got, ok := c.redisString(t, c.redisKey("session")); !ok || got != sid {
		t.Fatalf("Redis session key = %q ok=%v, want sid %q", got, ok, sid)
	}

	// Разные TTL по разной семантике: MK — 24h, сессия — 7d (как LTA).
	mkTTL := c.redisTTL(t, c.redisKey("mk"))
	sessTTL := c.redisTTL(t, c.redisKey("session"))
	if mkTTL < config.MasterKeyRedisTTL-30*time.Second || mkTTL > config.MasterKeyRedisTTL+time.Minute {
		t.Fatalf("masterkey TTL=%v, want ~%v", mkTTL, config.MasterKeyRedisTTL)
	}
	if sessTTL < config.RefreshTokenTTL-30*time.Second || sessTTL > config.RefreshTokenTTL+time.Minute {
		t.Fatalf("session TTL=%v, want ~%v", sessTTL, config.RefreshTokenTTL)
	}
	if sessTTL <= mkTTL {
		t.Fatalf("session TTL(%v) must follow RefreshTokenTTL and differ from MK TTL(%v)", sessTTL, mkTTL)
	}

	// До logout оба инстанса принимают токен и читают MK
	// (инстанс B лениво подгружает MK из общего Redis).
	if st, pr := c.protected(t, 0, li.Token, ""); st != http.StatusOK || !pr.OK || !pr.MKCached {
		t.Fatalf("instance A protected pre-logout: status=%d resp=%+v", st, pr)
	}
	if st, pr := c.protected(t, 1, li.Token, ""); st != http.StatusOK || !pr.OK || !pr.MKCached {
		t.Fatalf("instance B protected pre-logout: status=%d resp=%+v", st, pr)
	}

	// Logout приходит на инстанс B (не на тот, где выполнялся login),
	// с access-токеном в Authorization и refresh в cookie.
	st, lo := c.logout(t, 1, li.Token, li.Refresh)
	if st != http.StatusOK {
		t.Fatalf("logout status=%d", st)
	}
	if lo.Status != "ok" || !lo.SessionTerminated || lo.RedisDegraded || lo.CacheMode != "shared" {
		t.Fatalf("logout response unexpected: %+v", lo)
	}

	// Общие копии удалены, конкретные токены в strict-blacklist.
	if c.redisExists(c.redisKey("mk")) {
		t.Fatal("Redis masterkey copy must be deleted after logout")
	}
	if c.redisExists(c.redisKey("session")) {
		t.Fatal("Redis session:active key must be deleted after logout")
	}
	if !c.redisExists("tokens_blacklist:" + li.Token) {
		t.Fatal("presented access token must be blacklisted in Redis")
	}
	if !c.redisExists("tokens_blacklist:" + li.Refresh) {
		t.Fatal("presented refresh token must be blacklisted in Redis")
	}

	// После logout старый access-токен отклоняется на ОБОИХ инстансах,
	// повторно (никакого grace-period для доступа к защищённым роутам).
	for i := 0; i < 5; i++ {
		if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusUnauthorized {
			t.Fatalf("instance A post-logout iter %d: status=%d want 401", i, st)
		}
		if st, _ := c.protected(t, 1, li.Token, ""); st != http.StatusUnauthorized {
			t.Fatalf("instance B post-logout iter %d: status=%d want 401", i, st)
		}
	}

	// Refresh-эндпоинт также не выдаёт новую пару по отозванному LTA.
	refCookie := "MarusiaRefreshToken=" + li.Refresh
	refreshStatus, _, _ := c.do(t, http.MethodGet, c.baseURLs[0]+"/v1/auth/token/refresh", "", refCookie, nil)
	if refreshStatus != http.StatusUnauthorized {
		t.Fatalf("refresh after logout status=%d want 401", refreshStatus)
	}

	// MK не читается ни на одном инстансе (локальные кэши вычищены/гейтируются).
	if _, ok := c.exams[0].GetMasterKey(uid); ok {
		t.Fatal("exam A GetMasterKey must return false after logout")
	}
	if _, ok := c.exams[1].GetMasterKey(uid); ok {
		t.Fatal("exam B GetMasterKey must return false after logout")
	}

	// Повторный logout тем же токеном идемпотентен и возвращает 200.
	if st, _ := c.logout(t, 0, li.Token, li.Refresh); st != http.StatusOK {
		t.Fatalf("repeat logout status=%d want 200", st)
	}
}

// ─── Тест 2: отказ Redis → local-only деградация + восстановление. ──────────

func TestHTTPRedisDegradedLogoutAndRecovery(t *testing.T) {
	const uid uint64 = 700100000002
	const respID1 uint64 = 910002
	const respID2 uint64 = 910003

	c := newSessCluster(t, uid, sessClusterOpts{instances: 1, gateDown: true})
	c.seedMasterKey(sessTestPassword)

	// Login при недоступном Redis: успех + явный сигнал local-only.
	li := c.login(t, 0, respID1)
	if li.Status != http.StatusOK {
		t.Fatalf("degraded login status=%d body=%s", li.Status, li.Body)
	}
	if !li.RedisDegraded || li.SharedCache || li.CacheMode != "local" {
		t.Fatalf("degraded login must signal local-only, got %+v", li)
	}
	if !li.Degraded {
		t.Fatal("login must expose degraded=true alias alongside redis_degraded")
	}
	if !li.Master {
		t.Fatal("degraded login must still load MasterKey into local RAM")
	}
	c.unlimitReplace(respID1)

	// В local-only режиме токен работает на этом инстансе и MK читается.
	if st, pr := c.protected(t, 0, li.Token, ""); st != http.StatusOK || !pr.MKCached {
		t.Fatalf("protected in degraded mode: status=%d resp=%+v", st, pr)
	}
	if c.exams[0].RedisShared() {
		t.Fatal("Exam.RedisShared must report false while gate is down")
	}

	// Logout в деградации: 200 с сигналом degraded; локальное состояние
	// очищено и старый токен инвалидирован на этом инстансе.
	st, lo := c.logout(t, 0, li.Token, li.Refresh)
	if st != http.StatusOK {
		t.Fatalf("degraded logout status=%d", st)
	}
	if !lo.SessionTerminated || !lo.RedisDegraded || lo.SharedCache || lo.CacheMode != "local" {
		t.Fatalf("degraded logout response unexpected: %+v", lo)
	}
	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("old token after degraded logout: status=%d want 401", st)
	}
	if _, ok := c.exams[0].GetMasterKey(uid); ok {
		t.Fatal("local MasterKey cache must be cleared by degraded logout")
	}

	// Redis восстановился: новый login должен снова писать общий кэш и не
	// использовать состояниe деградационного периода.
	c.gates[0].down.Store(false)

	li2 := c.login(t, 0, respID2)
	if li2.Status != http.StatusOK {
		t.Fatalf("recovery login status=%d body=%s", li2.Status, li2.Body)
	}
	if li2.RedisDegraded || !li2.SharedCache || li2.CacheMode != "shared" {
		t.Fatalf("recovery login must signal shared mode, got %+v", li2)
	}
	c.unlimitReplace(respID2)

	if !c.redisExists(c.redisKey("session")) {
		t.Fatal("recovery login must write session:active to Redis")
	}
	if !c.redisExists(c.redisKey("mk")) {
		t.Fatal("recovery login must rewrite masterkey Redis copy")
	}
	if got, ok := c.redisString(t, c.redisKey("session")); !ok || got != sessJWTSID(t, li2.Token) {
		t.Fatal("Redis session sid must match the NEW token")
	}

	// Новый токен работает; старый деградационный — отклонён (новая эпоха
	// в общем Redis, локальная карта перезаписана новым sid).
	if st, pr := c.protected(t, 0, li2.Token, ""); st != http.StatusOK || !pr.OK {
		t.Fatalf("new token after recovery: status=%d resp=%+v", st, pr)
	}
	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("stale degraded token after recovery: status=%d want 401", st)
	}
}

// ─── Тест 3: Redis вообще не настроен (nil-клиент) — тот же контракт. ───────

func TestHTTPNoRedisConfiguredLocalOnly(t *testing.T) {
	const uid uint64 = 700100000003
	const respID uint64 = 910004

	c := newSessCluster(t, uid, sessClusterOpts{instances: 1, noRedis: true})
	c.seedMasterKey(sessTestPassword)
	c.unlimitReplace(respID)

	li := c.login(t, 0, respID)
	if li.Status != http.StatusOK {
		t.Fatalf("no-redis login status=%d body=%s", li.Status, li.Body)
	}
	if !li.RedisDegraded || li.SharedCache || li.CacheMode != "local" {
		t.Fatalf("no-redis login must be local-only: %+v", li)
	}
	if st, pr := c.protected(t, 0, li.Token, ""); st != http.StatusOK || !pr.MKCached {
		t.Fatalf("protected without redis: status=%d resp=%+v", st, pr)
	}

	st, lo := c.logout(t, 0, li.Token, li.Refresh)
	if st != http.StatusOK || !lo.RedisDegraded || lo.CacheMode != "local" {
		t.Fatalf("no-redis logout: status=%d resp=%+v", st, lo)
	}
	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("token after no-redis logout: status=%d want 401", st)
	}
}

// ─── Тест 4: конкурентные logout и доступ к защищённому эндпоинту. ─────────

func TestHTTPConcurrentLogoutAndAccess(t *testing.T) {
	const uid uint64 = 700100000004
	const respID uint64 = 910005

	// Задержка на session-операциях через gate расширяет окно
	// пересечения logout и параллельных запросов.
	c := newSessCluster(t, uid, sessClusterOpts{instances: 2, gateDelay: 2 * time.Millisecond})
	c.seedMasterKey(sessTestPassword)

	li := c.login(t, 0, respID)
	if li.Status != http.StatusOK {
		t.Fatalf("setup login status=%d body=%s", li.Status, li.Body)
	}
	c.unlimitReplace(respID)

	// Прогрев локальных MK-кэшей на обоих инстансах до гонки.
	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusOK {
		t.Fatalf("warmup A status=%d", st)
	}
	if st, _ := c.protected(t, 1, li.Token, ""); st != http.StatusOK {
		t.Fatalf("warmup B status=%d", st)
	}

	const workers = 24
	const iters = 40
	start := make(chan struct{})
	logoutDone := make(chan struct{})
	var accessWG sync.WaitGroup
	var logoutWG sync.WaitGroup
	var postLogoutSent atomic.Int64
	var admittedAfterLogout atomic.Int64
	var gateErr atomic.Int64
	var violationMu sync.Mutex
	var violations []string

	accessWG.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer accessWG.Done()
			<-start
			for j := 0; j < iters; j++ {
				inst := (i + j) % len(c.baseURLs)
				post := false
				select {
				case <-logoutDone:
					post = true
				default:
				}
				if post {
					postLogoutSent.Add(1)
				}
				st, _, _, err := c.doRaw(http.MethodGet, c.baseURLs[inst]+"/v1/test/protected", li.Token, "", nil)
				if err != nil {
					gateErr.Add(1)
					continue
				}
				if post && st != http.StatusUnauthorized {
					admittedAfterLogout.Add(1)
					violationMu.Lock()
					if len(violations) < 10 {
						violations = append(violations, "post-logout request got status "+strconv.Itoa(st))
					}
					violationMu.Unlock()
				}
			}
		}(i)
	}

	const logoutters = 6
	logoutWG.Add(logoutters)
	for i := 0; i < logoutters; i++ {
		go func(i int) {
			defer logoutWG.Done()
			<-start
			cookie := "MarusiaRefreshToken=" + li.Refresh
			st, _, _, err := c.doRaw(http.MethodPost,
				c.baseURLs[i%len(c.baseURLs)]+"/v1/auth/logout",
				li.Token, cookie, map[string]struct{}{})
			if err != nil || st != http.StatusOK {
				gateErr.Add(1)
			}
		}(i)
	}
	go func() {
		logoutWG.Wait()
		close(logoutDone)
	}()

	close(start)
	accessWG.Wait()
	logoutWG.Wait()

	if gateErr.Load() != 0 {
		t.Fatalf("HTTP transport errors during concurrency: %d", gateErr.Load())
	}
	if postLogoutSent.Load() == 0 {
		t.Fatal("test harness issue: no access request was initiated after logout completion")
	}
	if admittedAfterLogout.Load() != 0 {
		t.Fatalf("invariant violation: %d post-logout requests admitted (examples: %v)",
			admittedAfterLogout.Load(), violations)
	}

	// Финальный строгий проход: оба инстанса, много итераций.
	for i := 0; i < 20; i++ {
		for inst := 0; inst < len(c.baseURLs); inst++ {
			st, _, _, err := c.doRaw(http.MethodGet, c.baseURLs[inst]+"/v1/test/protected", li.Token, "", nil)
			if err != nil {
				t.Fatalf("final sweep inst=%d iter=%d: %v", inst, i, err)
			}
			if st != http.StatusUnauthorized {
				t.Fatalf("final sweep inst=%d iter=%d status=%d want 401", inst, i, st)
			}
		}
	}
	if c.redisExists(c.redisKey("session")) || c.redisExists(c.redisKey("mk")) {
		t.Fatal("Redis session/MK keys must remain absent after concurrent logout")
	}
	if _, ok := c.exams[0].GetMasterKey(uid); ok {
		t.Fatal("exam A MK readable after concurrent logout")
	}
	if _, ok := c.exams[1].GetMasterKey(uid); ok {
		t.Fatal("exam B MK readable after concurrent logout")
	}
}

// ─── Тест 5: logout принимает токен из JSON-тела (без заголовка/cookie). ────

func TestHTTPLogoutWithTokenInBody(t *testing.T) {
	const uid uint64 = 700100000005
	const respID uint64 = 910006

	c := newSessCluster(t, uid, sessClusterOpts{instances: 1})
	c.seedMasterKey(sessTestPassword)

	li := c.login(t, 0, respID)
	if li.Status != http.StatusOK || li.Token == "" {
		t.Fatalf("login failed: status=%d body=%s", li.Status, li.Body)
	}
	c.unlimitReplace(respID)

	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusOK {
		t.Fatalf("pre-logout protected status=%d want 200", st)
	}

	// Logout без Authorization и без cookie — токен только в теле.
	st, lo := c.logoutBody(t, 0, li.Token)
	if st != http.StatusOK {
		t.Fatalf("body logout status=%d", st)
	}
	if !lo.SessionTerminated || lo.RedisDegraded || lo.CacheMode != "shared" {
		t.Fatalf("body logout response unexpected: %+v", lo)
	}
	if st, _ := c.protected(t, 0, li.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("token after body logout status=%d want 401", st)
	}
	if c.redisExists(c.redisKey("session")) || c.redisExists(c.redisKey("mk")) {
		t.Fatal("Redis state must be cleared by body-token logout")
	}
}
