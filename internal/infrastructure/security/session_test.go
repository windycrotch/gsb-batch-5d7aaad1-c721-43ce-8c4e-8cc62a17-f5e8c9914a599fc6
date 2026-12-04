package exam

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"air_orchestrator/internal/config"
	"air_orchestrator/internal/domain/state"

	goredis "github.com/redis/go-redis/v9"
)

// memRedis — минимальный in-memory реализатор RedisClient для юнит-тестов
// механики сессий. Поддерживает TTL (время истечения) и инъекцию отказа.
type memRedis struct {
	mu       sync.Mutex
	data     map[string][]byte
	expires  map[string]time.Time
	ttls     map[string]time.Duration
	down     atomic.Bool
	setCount atomic.Int64
	delCount atomic.Int64
	getCount atomic.Int64
	failGet  func(key string) bool // опциональная точечная инжекция ошибки
}

func newMemRedis() *memRedis {
	return &memRedis{
		data:    make(map[string][]byte),
		expires: make(map[string]time.Time),
		ttls:    make(map[string]time.Duration),
	}
}

func (m *memRedis) isDown() bool { return m.down.Load() }

func (m *memRedis) maybeExpireLocked(key string) bool {
	if exp, ok := m.expires[key]; ok && !exp.IsZero() && time.Now().After(exp) {
		delete(m.data, key)
		delete(m.expires, key)
		delete(m.ttls, key)
		return true
	}
	return false
}

func (m *memRedis) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if m.isDown() {
		return errors.New("memredis: connection refused (simulated)")
	}
	m.setCount.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), value...)
	m.ttls[key] = ttl
	if ttl > 0 {
		m.expires[key] = time.Now().Add(ttl)
	} else {
		m.expires[key] = time.Time{}
	}
	return nil
}

func (m *memRedis) Expire(_ context.Context, key string, ttl time.Duration) (bool, error) {
	if m.isDown() {
		return false, errors.New("memredis: connection refused (simulated)")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; !ok || m.maybeExpireLocked(key) {
		return false, goredis.Nil
	}
	m.ttls[key] = ttl
	m.expires[key] = time.Now().Add(ttl)
	return true, nil
}

func (m *memRedis) Get(_ context.Context, key string) ([]byte, error) {
	m.getCount.Add(1)
	if m.isDown() {
		return nil, errors.New("memredis: connection refused (simulated)")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet != nil && m.failGet(key) {
		return nil, errors.New("memredis: injected get failure")
	}
	if m.maybeExpireLocked(key) {
		return nil, goredis.Nil
	}
	v, ok := m.data[key]
	if !ok {
		return nil, goredis.Nil
	}
	return append([]byte(nil), v...), nil
}

func (m *memRedis) Keys(_ context.Context, pattern string) ([]string, error) {
	if m.isDown() {
		return nil, errors.New("memredis: connection refused (simulated)")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.data {
		out = append(out, k)
	}
	return out, nil
}

func (m *memRedis) Del(_ context.Context, key string) error {
	if m.isDown() {
		return errors.New("memredis: connection refused (simulated)")
	}
	m.delCount.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	delete(m.expires, key)
	delete(m.ttls, key)
	return nil
}

func (m *memRedis) Close() error { return nil }

func (m *memRedis) snapshot(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.maybeExpireLocked(key)
	v, ok := m.data[key]
	return string(v), ok
}

// newSessionTestExam создаёт Exam с фиксированным JWT-ключом и тестовым
// appMasterKey (для шифрования MK в Redis).
func newSessionTestExam(t *testing.T, cli RedisClient) *Exam {
	t.Helper()
	old := state.MasterKey
	state.MasterKey = []byte("unit-test-app-master-key-for-session")
	t.Cleanup(func() { state.MasterKey = old })

	e := New()
	e.sessionKey = []byte("unit-test-jwt-session-key")
	if cli != nil {
		e.SetRedisClient(cli)
	}
	return e
}

const sessionTestUser uint64 = 424242

func TestSessionBeginAndVerifyShared(t *testing.T) {
	cli := newMemRedis()
	e := newSessionTestExam(t, cli)
	ctx := context.Background()

	sid, shared, err := e.BeginUserSession(ctx, sessionTestUser)
	if err != nil || sid == "" || !shared {
		t.Fatalf("BeginUserSession: sid=%q shared=%v err=%v", sid, shared, err)
	}
	if got, ok := cli.snapshot(sessionActiveRedisKey(sessionTestUser)); !ok || got != sid {
		t.Fatalf("session key in redis = %q ok=%v, want sid", got, ok)
	}
	if got := cli.ttls[sessionActiveRedisKey(sessionTestUser)]; got != config.RefreshTokenTTL {
		t.Fatalf("session TTL = %v, want %v (RefreshTokenTTL)", got, config.RefreshTokenTTL)
	}

	sta, lta, err := e.GenerateAccessTokenWithSession(sessionTestUser, 7, sid)
	if err != nil {
		t.Fatalf("GenerateAccessTokenWithSession: %v", err)
	}
	uid, rid, gotSID, err := e.VerifyAccessTokenContext(ctx, sta)
	if err != nil {
		t.Fatalf("verify STA before logout: %v", err)
	}
	if uid != sessionTestUser || rid != 7 || gotSID != sid {
		t.Fatalf("verified claims = (%d,%d,%q), want (%d,7,%q)", uid, rid, gotSID, sessionTestUser, sid)
	}
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, lta); err != nil {
		t.Fatalf("verify LTA before logout: %v", err)
	}

	// MasterKey записывается в Redis со своим собственным TTL (24h),
	// отличным от TTL сессии/токенов — семантики не должны выравниваться.
	mk := [32]byte{0x10, 0x20, 0x30}
	if err := e.saveMasterKeyToRedis(sessionTestUser, mk); err != nil {
		t.Fatalf("saveMasterKeyToRedis: %v", err)
	}
	if got := cli.ttls[masterKeyRedisKey(sessionTestUser)]; got != config.MasterKeyRedisTTL {
		t.Fatalf("MK TTL = %v, want %v", got, config.MasterKeyRedisTTL)
	}
	if config.MasterKeyRedisTTL == config.RefreshTokenTTL {
		t.Fatal("test setup error: MK TTL and refresh TTL must stay distinct constants")
	}

	// Пока сессия жива — MK читается.
	e.masterKeyCache.Store(sessionTestUser, mk)
	if gotMK, ok := e.GetMasterKey(sessionTestUser); !ok || gotMK != mk {
		t.Fatalf("GetMasterKey before logout: ok=%v match=%v", ok, gotMK == mk)
	}

	// ── Logout на «другом инстансе» не нужен: тот же Exam имитирует
	// координатор; ключи общие в Redis. ──
	sharedTerm, err := e.TerminateUserSession(ctx, sessionTestUser, []string{sta, lta})
	if err != nil || !sharedTerm {
		t.Fatalf("TerminateUserSession: shared=%v err=%v", sharedTerm, err)
	}

	if _, ok := cli.snapshot(sessionActiveRedisKey(sessionTestUser)); ok {
		t.Fatal("session:active key must be deleted from Redis after logout")
	}
	if _, ok := cli.snapshot(masterKeyRedisKey(sessionTestUser)); ok {
		t.Fatal("masterkey key must be deleted from Redis after logout")
	}
	if _, ok := cli.snapshot(tokenBlacklistRedisKey(sta)); !ok {
		t.Fatal("STA must be written to strict blacklist")
	}
	if _, ok := cli.snapshot(tokenBlacklistRedisKey(lta)); !ok {
		t.Fatal("LTA must be written to strict blacklist")
	}
	// TTL blacklist STA — примерно AccessTokenTTL (30m), LTA — RefreshTokenTTL (7d).
	if ttl := cli.ttls[tokenBlacklistRedisKey(sta)]; ttl > config.AccessTokenTTL+time.Second || ttl < config.AccessTokenTTL-5*time.Minute {
		t.Fatalf("STA blacklist TTL=%v outside remaining-life window around %v", ttl, config.AccessTokenTTL)
	}
	if ttl := cli.ttls[tokenBlacklistRedisKey(lta)]; ttl < config.RefreshTokenTTL-5*time.Minute {
		t.Fatalf("LTA blacklist TTL=%v too short, want ~%v", ttl, config.RefreshTokenTTL)
	}

	// Немедленный отказ старых токенов (без grace-period).
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("STA after logout err=%v, want ErrSessionRevoked", err)
	}
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, lta); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("LTA after logout err=%v, want ErrSessionRevoked", err)
	}
	if _, ok := e.GetMasterKey(sessionTestUser); ok {
		t.Fatal("GetMasterKey must return false after logout")
	}
}

func TestSessionDegradedLocalOnlyAndRecovery(t *testing.T) {
	cli := newMemRedis()
	cli.down.Store(true) // Redis недоступен с самого старта
	e := newSessionTestExam(t, cli)
	ctx := context.Background()

	// Login в деградации: успех, но shared=false.
	sid1, shared, err := e.BeginUserSession(ctx, sessionTestUser+1)
	if err != nil || shared || sid1 == "" {
		t.Fatalf("degraded Begin: sid=%q shared=%v err=%v", sid1, shared, err)
	}
	if e.RedisShared() {
		t.Fatal("RedisShared must be false while Redis is down")
	}
	sta1, _, err := e.GenerateAccessTokenWithSession(sessionTestUser+1, 11, sid1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta1); err != nil {
		t.Fatalf("local-only token must verify on this instance: %v", err)
	}

	// Локальный MasterKey доступен в деградации.
	mk := [32]byte{0x01}
	e.masterKeyCache.Store(sessionTestUser+1, mk)
	if got, ok := e.GetMasterKey(sessionTestUser + 1); !ok || got != mk {
		t.Fatalf("local MK must be readable in degraded mode: ok=%v", ok)
	}

	// Logout в деградации: локальная очистка + инвалидация локального токена.
	if _, err := e.TerminateUserSession(ctx, sessionTestUser+1, []string{sta1}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta1); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("degraded logout must revoke local token, got err=%v", err)
	}
	if _, ok := e.GetMasterKey(sessionTestUser + 1); ok {
		t.Fatal("local MK cache must be cleared by degraded logout")
	}

	// Redis восстановился: новый login открывает новую эпоху и пишет в shared.
	cli.down.Store(false)
	sid2, shared2, err := e.BeginUserSession(ctx, sessionTestUser+1)
	if err != nil || !shared2 || sid2 == sid1 {
		t.Fatalf("recovery Begin: sid=%q shared=%v err=%v", sid2, shared2, err)
	}
	if !e.RedisShared() {
		t.Fatal("RedisShared must become true after recovery")
	}
	if got, ok := cli.snapshot(sessionActiveRedisKey(sessionTestUser + 1)); !ok || got != sid2 {
		t.Fatal("recovery login must publish new sid to Redis")
	}
	sta2, _, err := e.GenerateAccessTokenWithSession(sessionTestUser+1, 11, sid2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta2); err != nil {
		t.Fatalf("new token after recovery must verify: %v", err)
	}
	// Старый токен деградационной эпохи не должен пройти: Redis хранит новый sid.
	if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta1); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("stale degraded token must be rejected after recovery, got err=%v", err)
	}
}

func TestSessionConcurrentLogoutAndVerify(t *testing.T) {
	cli := newMemRedis()
	e := newSessionTestExam(t, cli)
	ctx := context.Background()
	uid := sessionTestUser + 2

	sid, _, err := e.BeginUserSession(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	sta, lta, err := e.GenerateAccessTokenWithSession(uid, 22, sid)
	if err != nil {
		t.Fatal(err)
	}
	e.masterKeyCache.Store(uid, [32]byte{0x09})

	const accessors = 32
	var wg sync.WaitGroup
	start := make(chan struct{})

	// Конкурентные проверки токена.
	for i := 0; i < accessors; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				tok := sta
				if i%2 == 0 {
					tok = lta
				}
				if _, _, _, verr := e.VerifyAccessTokenContext(ctx, tok); verr == nil {
					// Допустимо только до момента терминации; после Terminate
					// все проверки должны падать. Флаг ниже проверяется после
					// завершения logout через финальный барьер.
				}
				_, _ = e.GetMasterKey(uid)
			}
		}(i)
	}

	// Несколько конкурентных logout'ов с одинаковыми токенами.
	var logoutWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		logoutWG.Add(1)
		go func() {
			defer logoutWG.Done()
			<-start
			_, _ = e.TerminateUserSession(ctx, uid, []string{sta, lta})
		}()
	}

	close(start)
	logoutWG.Wait()
	wg.Wait()

	// После завершения всех logout'ов — строгий инвариант.
	for i := 0; i < 100; i++ {
		if _, _, _, err := e.VerifyAccessTokenContext(ctx, sta); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("post-concurrency STA verify iter %d: err=%v", i, err)
		}
		if _, _, _, err := e.VerifyAccessTokenContext(ctx, lta); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("post-concurrency LTA verify iter %d: err=%v", i, err)
		}
		if _, ok := e.GetMasterKey(uid); ok {
			t.Fatalf("post-concurrency GetMasterKey iter %d must be false", i)
		}
	}
	if got, ok := cli.snapshot(sessionActiveRedisKey(uid)); ok {
		t.Fatalf("session key leaked after concurrent logout: %q", got)
	}
}
