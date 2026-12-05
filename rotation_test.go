package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xAmarnath/gogram/telegram"
)

// ---- 测试基础设施 -------------------------------------------------------

type migrAuthReply struct {
	status int
	header http.Header
	body   map[string]any
	raw    []byte
}

func migrAuthGet(t *testing.T, srv *httptest.Server, query url.Values) migrAuthReply {
	t.Helper()
	u := srv.URL + "/authcheck"
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET %s 失败: %v", u, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应体失败: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return migrAuthReply{status: resp.StatusCode, header: resp.Header.Clone(), body: body, raw: raw}
}

// migrStreamGate 命中真实 /stream 鉴权入口: 鉴权通过后会因测试环境无 Telegram
// 客户端而返回 404（对应客户端未就绪），鉴权失败则在更早的 handleParams 处
// 返回 401。因此状态码 401 vs 非 401 可精确区分鉴权结果。
func migrStreamGate(t *testing.T, srv *httptest.Server, query url.Values) (int, http.Header) {
	t.Helper()
	u := srv.URL + "/stream?" + query.Encode()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatalf("构造 /stream 请求失败: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /stream 失败: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Clone()
}

// migrSetupInfos 在独立临时目录构造一份配置并初始化 Infos, 同时把包级全局
// infos 指向它（handleMain/dispatchBotCommand 都使用该全局），返回真实
// httptest 服务器。测试结束自动恢复全局并关闭服务器。
func migrSetupInfos(t *testing.T, cfg *Conf) (*Infos, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	if cfg == nil {
		cfg = &Conf{}
	}
	if cfg.UserID == 0 {
		cfg.UserID = 42
	}
	if err := saveConf(cfg, dir); err != nil {
		t.Fatalf("保存初始配置失败: %v", err)
	}
	inf, err := newInfos("", dir)
	if err != nil {
		t.Fatalf("初始化 Infos 失败: %v", err)
	}
	old := infos
	infos = inf
	srv := httptest.NewServer(http.HandlerFunc(handleMain))
	t.Cleanup(func() {
		srv.Close()
		infos = old
	})
	return inf, srv, dir
}

func migrQueryValues(pairs ...string) url.Values {
	if len(pairs)%2 != 0 {
		panic("pairs must be key/value")
	}
	q := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		q.Set(pairs[i], pairs[i+1])
	}
	return q
}

func migrAssertOK(t *testing.T, r migrAuthReply, wantGeneration AuthGeneration, wantCredential string) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, body=%s", r.status, string(r.raw))
	}
	if r.body["ok"] != true {
		t.Fatalf("响应未标记 ok: %s", string(r.raw))
	}
	if got := AuthGeneration(fmt.Sprint(r.body["generation"])); got != wantGeneration {
		t.Fatalf("generation = %q, 期望 %q (body=%s)", got, wantGeneration, string(r.raw))
	}
	if wantCredential != "" && fmt.Sprint(r.body["credential"]) != wantCredential {
		t.Fatalf("credential = %q, 期望 %q (body=%s)", r.body["credential"], wantCredential, string(r.raw))
	}
	if h := r.header.Get("X-Auth-Generation"); h != string(wantGeneration) {
		t.Fatalf("响应头 X-Auth-Generation = %q, 期望 %q", h, wantGeneration)
	}
}

func migrAssertDenied(t *testing.T, r migrAuthReply, wantReasonContains string) {
	t.Helper()
	if r.status != http.StatusUnauthorized {
		t.Fatalf("期望 401, 实际 %d, body=%s", r.status, string(r.raw))
	}
	if r.body["ok"] == true {
		t.Fatalf("本应拒绝但响应 ok=true: %s", string(r.raw))
	}
	if wantReasonContains != "" {
		reason, _ := r.body["error"].(string)
		if !strings.Contains(reason, wantReasonContains) {
			t.Fatalf("拒绝原因 %q 不包含 %q (body=%s)", reason, wantReasonContains, string(r.raw))
		}
	}
}

// ---- 配置/参数解析 -------------------------------------------------------

func TestMigr_RotationGraceParsing(t *testing.T) {
	cases := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{"30s", 30 * time.Second, false},
		{"2m", 2 * time.Minute, false},
		{"1h", time.Hour, false},
		{"90", 90 * time.Minute, false}, // 纯数字按分钟
		{"0", 0, false},
		{"", 0, true},
		{"abc", 0, true},
		{"-5s", 0, true},
	}
	for _, tc := range cases {
		got, err := parseGraceDuration(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseGraceDuration(%q) 期望错误, 得到 %v", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseGraceDuration(%q) 意外错误: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseGraceDuration(%q) = %v, 期望 %v", tc.raw, got, tc.want)
		}
	}

	cmdCases := []struct {
		content      string
		wantPassword string
		wantGrace    string
	}{
		{"newpass 30s", "newpass", "30s"},
		{"my secret pass 10m", "my secret pass", "10m"},    // 密码可含空格
		{"plainpassword", "plainpassword", ""},             // 无尾随时长 -> 整串都是密码
		{"password ending 123", "password ending 123", ""}, // 裸数字不被当作命令宽限
		{"x 0", "x", "0"},
	}
	for _, tc := range cmdCases {
		pw, grace := splitPasswordCommand(tc.content)
		if pw != tc.wantPassword || grace != tc.wantGrace {
			t.Errorf("splitPasswordCommand(%q) = (%q,%q), 期望 (%q,%q)",
				tc.content, pw, grace, tc.wantPassword, tc.wantGrace)
		}
	}

	c := &Conf{PasswordGraceText: "45s", PasswordGraceSeconds: 120, PasswordGraceMinutes: 5}
	if got := configuredGraceDuration(c); got != 45*time.Second {
		t.Errorf("宽限优先级错误: text 应优先, got %v", got)
	}
	c = &Conf{PasswordGraceSeconds: 120, PasswordGraceMinutes: 5}
	if got := configuredGraceDuration(c); got != 120*time.Second {
		t.Errorf("秒配置应优先于分钟, got %v", got)
	}
	c = &Conf{PasswordGraceMinutes: 5}
	if got := configuredGraceDuration(c); got != 5*time.Minute {
		t.Errorf("分钟配置解析错误, got %v", got)
	}
	c = &Conf{}
	if got := configuredGraceDuration(c); got != 0 {
		t.Errorf("未配置宽限应为 0（立即失效）, got %v", got)
	}
}

// ---- A8: 未改密码时既有行为不变 ------------------------------------------

func TestMigr_A8_BaselineAuthUnchanged(t *testing.T) {
	_, srv, _ := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "pw-baseline",
	})

	// 明文 key
	r := migrAuthGet(t, srv, migrQueryValues("key", "pw-baseline"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")

	// 当代 v2 令牌
	v2 := signedHash(42, "pw-baseline")
	r = migrAuthGet(t, srv, migrQueryValues("hash", v2))
	migrAssertOK(t, r, AuthGenerationCurrent, "v2")
	if r.body["migrated"] == true {
		t.Fatal("未轮换时不应标记 migrated")
	}

	// 当代六位短 hash（开关默认关闭, 仍可用）
	legacy := legacyHash(42, "pw-baseline")
	if len(legacy) != 6 {
		t.Fatalf("legacy hash 应为 6 位, got %q", legacy)
	}
	r = migrAuthGet(t, srv, migrQueryValues("hash", legacy))
	migrAssertOK(t, r, AuthGenerationCurrent, "legacy-hash")
	if r.header.Get("X-Auth-Legacy-Hash") != "1" {
		t.Fatal("旧六位 hash 应带 X-Auth-Legacy-Hash: 1")
	}

	// 错误凭据一律 401
	migrAssertDenied(t, migrAuthGet(t, srv, migrQueryValues("key", "wrong")), "无效的密码")
	migrAssertDenied(t, migrAuthGet(t, srv, migrQueryValues("hash", "v2_deadbeef")), "无效的哈希")
	migrAssertDenied(t, migrAuthGet(t, srv, url.Values{}), "没有权限")

	// 兼容入口 checkPass 行为保持
	if err := checkPass(migrQueryValues("key", "pw-baseline")); err != nil {
		t.Fatalf("checkPass 正确 key 应通过: %v", err)
	}
	if err := checkPass(migrQueryValues("key", "nope")); err == nil {
		t.Fatal("checkPass 错误密码应失败")
	}

	// 根状态接口暴露轮换状态对象, 且初始代数为 0
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var root map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		t.Fatal(err)
	}
	rot, ok := root["密码轮换"].(map[string]any)
	if !ok {
		t.Fatalf("根接口缺少 密码轮换 状态: %#v", root["密码轮换"])
	}
	if rot["generation"].(float64) != 0 || rot["previousGraceActive"] == true {
		t.Fatalf("初始轮换状态异常: %#v", rot)
	}

	// POST /authcheck 不允许
	postResp, err := http.Post(srv.URL+"/authcheck", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /authcheck 期望 405, got %d", postResp.StatusCode)
	}

	// 未设置密码时鉴权完全放开（既有行为）
	_, srv2, _ := migrSetupInfos(t, &Conf{UserID: 7})
	r = migrAuthGet(t, srv2, migrQueryValues("key", "anything"))
	migrAssertOK(t, r, AuthGenerationCurrent, "open")
}

// ---- A1: 轮换后宽限期内旧代凭据可用且区分上一代 ---------------------------

func TestMigr_A1_RotationGraceAcceptsPreviousAndLabels(t *testing.T) {
	inf, srv, dir := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "old-secret", PasswordGraceSeconds: 120,
	})

	// 核心方法记录传入的精确宽限; 命令/CLI 层负责把配置默认解析后传入。
	if err := inf.RotatePassword("new-secret", 120*time.Second); err != nil {
		t.Fatalf("轮换失败: %v", err)
	}
	after := inf.Conf.Load()
	if after.Password != "new-secret" || after.PreviousPassword != "old-secret" {
		t.Fatalf("轮换后密码代际错误: cur=%q prev=%q", after.Password, after.PreviousPassword)
	}
	if after.PasswordGeneration != 1 || after.PasswordGrace != 120*time.Second || after.PasswordRotatedAt == nil {
		t.Fatalf("轮换记录不完整: gen=%d grace=%v at=%v", after.PasswordGeneration, after.PasswordGrace, after.PasswordRotatedAt)
	}

	oldV2 := signedHash(42, "old-secret")
	oldLegacy := legacyHash(42, "old-secret")
	newV2 := signedHash(42, "new-secret")

	// 旧明文 key -> 上一代迁移
	r := migrAuthGet(t, srv, migrQueryValues("key", "old-secret"))
	migrAssertOK(t, r, AuthGenerationPrevious, "key")
	if r.body["migrated"] != true {
		t.Fatalf("旧 key 必须标记 migrated: %s", string(r.raw))
	}
	if r.header.Get("X-Auth-Migration") != "previous-generation-grace" {
		t.Fatalf("缺少迁移响应头: %#v", r.header)
	}
	if rem, _ := r.body["graceRemainingSeconds"].(float64); rem < 100 {
		t.Fatalf("宽限剩余异常: %.2f", rem)
	}

	// 旧 v2 令牌 -> 上一代
	r = migrAuthGet(t, srv, migrQueryValues("hash", oldV2))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
	if r.body["migrated"] != true {
		t.Fatalf("旧 v2 必须标记 migrated: %s", string(r.raw))
	}
	if h := r.header.Get("X-Auth-Grace-Remaining-Seconds"); h == "" {
		t.Fatal("旧代响应应携带宽限剩余秒数头")
	}

	// 旧六位 hash -> 上一代（开关关闭时）
	r = migrAuthGet(t, srv, migrQueryValues("hash", oldLegacy))
	migrAssertOK(t, r, AuthGenerationPrevious, "legacy-hash")
	if r.body["legacyHash"] != true || r.header.Get("X-Auth-Legacy-Hash") != "1" {
		t.Fatalf("旧六位 hash 标记错误: %s", string(r.raw))
	}

	// 新代凭据只走当代
	r = migrAuthGet(t, srv, migrQueryValues("key", "new-secret"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")
	r = migrAuthGet(t, srv, migrQueryValues("hash", newV2))
	migrAssertOK(t, r, AuthGenerationCurrent, "v2")

	// 真实受保护入口 /stream 同样体现迁移状态（鉴权先于媒体/Telegram 依赖）
	status, hdr := migrStreamGate(t, srv, migrQueryValues("cid", "123", "mid", "456", "hash", oldV2))
	if status == http.StatusUnauthorized {
		t.Fatal("旧代 v2 在宽限期内不应被 /stream 拒绝")
	}
	if hdr.Get("X-Auth-Generation") != string(AuthGenerationPrevious) {
		t.Fatalf("/stream 响应头代际错误: %q (status=%d)", hdr.Get("X-Auth-Generation"), status)
	}
	status, _ = migrStreamGate(t, srv, migrQueryValues("cid", "123", "mid", "456", "hash", "v2-bogus"))
	if status != http.StatusUnauthorized {
		t.Fatalf("/stream 非法令牌应 401, got %d", status)
	}

	// 轮换状态确实落盘, 且与内存一致
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("读取落盘配置失败: %v", err)
	}
	var persisted Conf
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("解析落盘配置失败: %v", err)
	}
	if persisted.Password != "new-secret" || persisted.PreviousPassword != "old-secret" {
		t.Fatalf("落盘代际状态错误: cur=%q prev=%q", persisted.Password, persisted.PreviousPassword)
	}
	if persisted.PasswordGrace != 120*time.Second || persisted.PasswordRotatedAt == nil {
		t.Fatalf("落盘轮换计时字段错误: grace=%v rotatedAt=%v", persisted.PasswordGrace, persisted.PasswordRotatedAt)
	}
}

// ---- A2: 宽限期结束旧代令牌被拒（含确定性时钟边界） ------------------------

func TestMigr_A2_VerifyAuthGraceBoundaryClock(t *testing.T) {
	rotAt := time.Now().Add(-1500 * time.Millisecond)
	c := &Conf{
		Password: "new", PreviousPassword: "old",
		PasswordRotatedAt: &rotAt, PasswordGrace: time.Second,
	}
	oldV2 := signedHash(42, "old")
	index := map[string]HashEntry{
		oldV2:                 {UID: 42, Generation: AuthGenerationPrevious},
		signedHash(42, "new"): {UID: 42, Generation: AuthGenerationCurrent},
	}
	q := url.Values{}
	q.Set("hash", oldV2)

	// 宽限中点: 通过且标记上一代
	res := verifyAuth(c, index, q, rotAt.Add(500*time.Millisecond))
	if !res.OK || res.Generation != AuthGenerationPrevious || !res.Migrated {
		t.Fatalf("宽限中点应按上一代通过: %+v", res)
	}
	// 恰好到期（remaining == 0）: 必须拒绝, 不留边界空窗
	res = verifyAuth(c, index, q, rotAt.Add(time.Second))
	if res.OK {
		t.Fatalf("宽限恰好结束时旧代令牌必须拒绝: %+v", res)
	}
	// 到期之后: 拒绝
	res = verifyAuth(c, index, q, rotAt.Add(1500*time.Millisecond))
	if res.OK || !strings.Contains(res.Reason, "宽限") {
		t.Fatalf("到期后应拒绝并给出宽限原因: %+v", res)
	}
	// 当代令牌在任何时刻都可用
	qNew := url.Values{}
	qNew.Set("hash", signedHash(42, "new"))
	for _, now := range []time.Time{rotAt.Add(-time.Hour), rotAt, rotAt.Add(time.Second), rotAt.Add(24 * time.Hour)} {
		if res := verifyAuth(c, index, qNew, now); !res.OK || res.Generation != AuthGenerationCurrent {
			t.Fatalf("当代令牌在 %v 应始终通过: %+v", now, res)
		}
	}
	// 旧明文 key 同样受宽限约束
	qKeyOld := url.Values{}
	qKeyOld.Set("key", "old")
	if res := verifyAuth(c, index, qKeyOld, rotAt.Add(500*time.Millisecond)); !res.OK {
		t.Fatalf("宽限内旧 key 应通过: %+v", res)
	}
	if res := verifyAuth(c, index, qKeyOld, rotAt.Add(2*time.Second)); res.OK {
		t.Fatalf("到期后旧 key 必须拒绝: %+v", res)
	}

	// grace=0（立即失效）: 即使刚轮换完也不接受上一代
	zero := time.Now()
	c0 := &Conf{Password: "new", PreviousPassword: "old", PasswordRotatedAt: &zero, PasswordGrace: 0}
	if active, rem := previousGraceState(c0, zero); active || rem != 0 {
		t.Fatalf("grace=0 不应有宽限: active=%v rem=%v", active, rem)
	}
	if res := verifyAuth(c0, index, q, zero); res.OK {
		t.Fatal("grace=0 时旧代令牌必须立即失效")
	}
}

func TestMigr_A2_HTTPGraceExpiryRealTime(t *testing.T) {
	inf, srv, _ := migrSetupInfos(t, &Conf{UserID: 42, Password: "old-secret"})
	if err := inf.RotatePassword("new-secret", 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	oldV2 := signedHash(42, "old-secret")
	newV2 := signedHash(42, "new-secret")

	// 宽限期内（轮换刚完成）
	r := migrAuthGet(t, srv, migrQueryValues("hash", oldV2))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")

	// 等待真实宽限结束
	time.Sleep(1900 * time.Millisecond)

	r = migrAuthGet(t, srv, migrQueryValues("hash", oldV2))
	migrAssertDenied(t, r, "宽限")

	r = migrAuthGet(t, srv, migrQueryValues("key", "old-secret"))
	migrAssertDenied(t, r, "无效的密码")

	// 新代令牌仍可用
	r = migrAuthGet(t, srv, migrQueryValues("hash", newV2))
	migrAssertOK(t, r, AuthGenerationCurrent, "v2")
	r = migrAuthGet(t, srv, migrQueryValues("key", "new-secret"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")

	// 真实 /stream 入口在过期后同样 401
	status, _ := migrStreamGate(t, srv, migrQueryValues("cid", "1", "mid", "2", "hash", oldV2))
	if status != http.StatusUnauthorized {
		t.Fatalf("宽限结束后 /stream 旧代令牌应 401, got %d", status)
	}
}

// ---- A3: disableLegacyHash 硬开关（含运行时热切换） ----------------------

func TestMigr_A3_DisableLegacyHashSwitch(t *testing.T) {
	inf, srv, _ := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "old-secret", PasswordGraceSeconds: 600, DisableLegacyHash: false,
	})
	if err := inf.RotatePassword("new-secret", 600*time.Second); err != nil {
		t.Fatal(err)
	}
	oldLegacy := legacyHash(42, "old-secret")
	oldV2 := signedHash(42, "old-secret")

	// 开关关闭 + 宽限期: 旧六位 hash 可用（上一代）
	r := migrAuthGet(t, srv, migrQueryValues("hash", oldLegacy))
	migrAssertOK(t, r, AuthGenerationPrevious, "legacy-hash")

	// 运行时开启开关（走同一 atomic 配置发布 + 索引重建 + 落盘路径）
	if err := inf.refreshConf(func(c *Conf) { c.DisableLegacyHash = true }); err != nil {
		t.Fatalf("切换 disableLegacyHash 落盘失败: %v", err)
	}
	r = migrAuthGet(t, srv, migrQueryValues("hash", oldLegacy))
	migrAssertDenied(t, r, "禁用")

	// 开关开启后: 旧 v2 与明文 key 仍按宽限迁移通过
	r = migrAuthGet(t, srv, migrQueryValues("hash", oldV2))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
	r = migrAuthGet(t, srv, migrQueryValues("key", "old-secret"))
	migrAssertOK(t, r, AuthGenerationPrevious, "key")
	// 新代凭据不受影响
	r = migrAuthGet(t, srv, migrQueryValues("key", "new-secret"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")

	// 重新关闭开关: 六位 hash 立即恢复（索引随快照重建）
	if err := inf.refreshConf(func(c *Conf) { c.DisableLegacyHash = false }); err != nil {
		t.Fatal(err)
	}
	r = migrAuthGet(t, srv, migrQueryValues("hash", oldLegacy))
	migrAssertOK(t, r, AuthGenerationPrevious, "legacy-hash")

	// 初始配置即为 true 的进程: 旧六位 hash 从一开始就不进索引/不被接受
	inf2, srv2, _ := migrSetupInfos(t, &Conf{
		UserID: 7, Password: "p", PasswordGraceSeconds: 600, DisableLegacyHash: true,
	})
	if err := inf2.RotatePassword("q", 600*time.Second); err != nil {
		t.Fatal(err)
	}
	r = migrAuthGet(t, srv2, migrQueryValues("hash", legacyHash(7, "p")))
	migrAssertDenied(t, r, "禁用")
	r = migrAuthGet(t, srv2, migrQueryValues("hash", signedHash(7, "p")))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
}

// ---- A4: 连续两次改密码, 第一代彻底失效, 只保留两代 -----------------------

func TestMigr_A4_DoubleRotationDropsFirstGeneration(t *testing.T) {
	inf, srv, dir := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "p1", PasswordGraceSeconds: 600,
	})
	if err := inf.RotatePassword("p2", 600*time.Second); err != nil { // 第一次: p1 -> p2
		t.Fatal(err)
	}
	if err := inf.RotatePassword("p3", 600*time.Second); err != nil { // 第二次: p2 -> p3, p1 被淘汰
		t.Fatal(err)
	}

	// 第一代 p1 的所有凭据一律失效
	for _, q := range []url.Values{
		migrQueryValues("key", "p1"),
		migrQueryValues("hash", signedHash(42, "p1")),
		migrQueryValues("hash", legacyHash(42, "p1")),
	} {
		r := migrAuthGet(t, srv, q)
		if r.status != http.StatusUnauthorized {
			t.Fatalf("第一代凭据应被拒绝 (%s): status=%d body=%s", q.Encode(), r.status, string(r.raw))
		}
	}

	// 第二代 p2 成为上一代, 宽限内可用并标记 previous
	r := migrAuthGet(t, srv, migrQueryValues("key", "p2"))
	migrAssertOK(t, r, AuthGenerationPrevious, "key")
	r = migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "p2")))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
	r = migrAuthGet(t, srv, migrQueryValues("hash", legacyHash(42, "p2")))
	migrAssertOK(t, r, AuthGenerationPrevious, "legacy-hash")

	// 第三代 p3 为当代
	r = migrAuthGet(t, srv, migrQueryValues("key", "p3"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")
	r = migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "p3")))
	migrAssertOK(t, r, AuthGenerationCurrent, "v2")

	// 落盘状态只记录两代, 且不含 p1
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted Conf
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Password != "p3" || persisted.PreviousPassword != "p2" || persisted.PasswordGeneration != 2 {
		t.Fatalf("两次轮换后落盘状态错误: %+v", persisted)
	}
	if strings.Contains(string(raw), `"p1"`) {
		t.Fatalf("落盘配置不应再包含第一代密码 p1: %s", string(raw))
	}
}

// ---- A5: 重启后按真实经过时间继续计算宽限 --------------------------------

func TestMigr_A5_RestartGraceUsesRealElapsedTime(t *testing.T) {
	dir := t.TempDir()
	cfg := &Conf{UserID: 42, Password: "old-pw", PasswordGraceSeconds: 60}
	if err := saveConf(cfg, dir); err != nil {
		t.Fatal(err)
	}
	inf1, err := newInfos("", dir)
	if err != nil {
		t.Fatal(err)
	}
	// 记录一个 30 秒的轮换窗口
	if err := inf1.RotatePassword("new-pw", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	// 真实流逝约 1.2 秒后“重启进程”: 重新从磁盘加载配置与轮换状态
	time.Sleep(1200 * time.Millisecond)
	inf2, err := newInfos("", dir)
	if err != nil {
		t.Fatalf("重启加载配置失败: %v", err)
	}
	oldV2 := signedHash(42, "old-pw")

	old := infos
	infos = inf2
	srv := httptest.NewServer(http.HandlerFunc(handleMain))
	defer func() { srv.Close(); infos = old }()

	r := migrAuthGet(t, srv, migrQueryValues("hash", oldV2))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
	rem, _ := r.body["graceRemainingSeconds"].(float64)
	// 关键断言: 剩余约 28.8 秒, 而不是重置后的 30 秒, 也没有被延长
	if rem > 29.8 {
		t.Fatalf("重启后宽限被重置/延长: remaining=%.2f (期望约 28.8)", rem)
	}
	if rem < 25 {
		t.Fatalf("重启后宽限剩余异常偏短: remaining=%.2f", rem)
	}
	hdrRem := r.header.Get("X-Auth-Grace-Remaining-Seconds")
	if hdrRem == "" {
		t.Fatal("重启后响应缺少宽限剩余头")
	}

	// 重启加载的索引同样包含上一代条目
	entry, ok := inf2.lookupHash(oldV2)
	if !ok || entry.Generation != AuthGenerationPrevious {
		t.Fatalf("重启后旧代索引缺失或代际错误: %+v ok=%v", entry, ok)
	}
}

func TestMigr_A5_RestartAfterGraceExpiryDenies(t *testing.T) {
	dir := t.TempDir()
	cfg := &Conf{UserID: 7, Password: "old-pw"}
	if err := saveConf(cfg, dir); err != nil {
		t.Fatal(err)
	}
	inf1, err := newInfos("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := inf1.RotatePassword("new-pw", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	// 宽限结束后再重启: 绝对时间戳决定已过期, 不得因重启复活
	time.Sleep(2600 * time.Millisecond)
	inf2, err := newInfos("", dir)
	if err != nil {
		t.Fatal(err)
	}
	oldV2 := signedHash(7, "old-pw")
	res := inf2.authenticate(migrQueryValues("hash", oldV2), time.Now())
	if res.OK {
		t.Fatalf("重启后已过期的旧代令牌不应复活: %+v", res)
	}
	newV2 := signedHash(7, "new-pw")
	if res := inf2.authenticate(migrQueryValues("hash", newV2), time.Now()); !res.OK {
		t.Fatalf("重启后当代令牌应可用: %+v", res)
	}
}

// ---- A6: 落盘失败时内存状态保持轮换前 -------------------------------------

func TestMigr_A6_SaveFailureKeepsMemoryPreRotation(t *testing.T) {
	dir := t.TempDir()
	cfg := &Conf{UserID: 42, Password: "old-pw", PasswordGraceSeconds: 60}
	if err := saveConf(cfg, dir); err != nil {
		t.Fatal(err)
	}
	inf, err := newInfos("", dir)
	if err != nil {
		t.Fatal(err)
	}
	oldGlobal := infos
	infos = inf
	srv := httptest.NewServer(http.HandlerFunc(handleMain))
	defer func() { srv.Close(); infos = oldGlobal }()

	// 轮换前: 旧密码是当代
	r := migrAuthGet(t, srv, migrQueryValues("key", "old-pw"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")

	// 构造持久化失败: FilesPath 指向“一个普通文件之下的不存在目录”,
	// 临时文件创建/配置替换必然失败。
	blocker := filepath.Join(dir, "blocker-file")
	if err := os.WriteFile(blocker, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	inf.FilesPath = filepath.Join(blocker, "nested-files")

	err = inf.RotatePassword("new-pw", 60*time.Second)
	if err == nil {
		t.Fatal("落盘失败时 RotatePassword 必须返回错误")
	}

	// 内存必须保持轮换前: 当代仍是 old-pw, 没有上一代状态
	cur := inf.Conf.Load()
	if cur.Password != "old-pw" || cur.PreviousPassword != "" || cur.PasswordGeneration != 0 {
		t.Fatalf("落盘失败后内存状态被污染: %+v", cur)
	}
	// 旧密码/旧令牌仍按原“当代”规则通过; 新密码不被接受
	r = migrAuthGet(t, srv, migrQueryValues("key", "old-pw"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")
	r = migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "old-pw")))
	migrAssertOK(t, r, AuthGenerationCurrent, "v2")
	migrAssertDenied(t, migrAuthGet(t, srv, migrQueryValues("key", "new-pw")), "无效的密码")

	// 磁盘配置同样保持轮换前
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted Conf
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Password != "old-pw" || persisted.PreviousPassword != "" {
		t.Fatalf("落盘失败后磁盘配置不应改变: %+v", persisted)
	}

	// 恢复可写路径后轮换可以成功, 证明失败是路径注入而非状态机损坏
	inf.FilesPath = dir
	if err := inf.RotatePassword("new-pw", 60*time.Second); err != nil {
		t.Fatalf("恢复路径后轮换应成功: %v", err)
	}
	r = migrAuthGet(t, srv, migrQueryValues("key", "new-pw"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")
	r = migrAuthGet(t, srv, migrQueryValues("key", "old-pw"))
	migrAssertOK(t, r, AuthGenerationPrevious, "key")
}

// ---- A7: 并发轮换与并发校验的一致性 --------------------------------------

func TestMigr_A7_ConcurrentRotationAndAuthNoGap(t *testing.T) {
	inf, srv, _ := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "gen0-secret", PasswordGraceSeconds: 300,
	})

	const readers = 32
	const iterations = 150
	var accepted, rejected, transportErr int64
	var firstReject sync.Mutex
	firstRejectMsg := ""

	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		useV2 := i%2 == 0
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 10 * time.Second}
			for j := 0; j < iterations; j++ {
				q := url.Values{}
				if useV2 {
					q.Set("hash", signedHash(42, "gen0-secret"))
				} else {
					q.Set("key", "gen0-secret")
				}
				resp, err := client.Get(srv.URL + "/authcheck?" + q.Encode())
				if err != nil {
					atomic.AddInt64(&transportErr, 1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					atomic.AddInt64(&accepted, 1)
				} else {
					atomic.AddInt64(&rejected, 1)
					firstReject.Lock()
					if firstRejectMsg == "" {
						firstRejectMsg = fmt.Sprintf("status=%d q=%s", resp.StatusCode, q.Encode())
					}
					firstReject.Unlock()
				}
			}
		}()
	}

	// 读者已在途时执行唯一一次轮换（长宽限保证旧代在轮换后仍合法）
	time.Sleep(20 * time.Millisecond)
	if err := inf.RotatePassword("gen1-secret", 300*time.Second); err != nil {
		t.Fatalf("并发轮换失败: %v", err)
	}
	// 轮换后再跑一小段时间读者, 覆盖发布之后的判定
	time.Sleep(50 * time.Millisecond)
	wg.Wait()

	if transportErr != 0 {
		t.Fatalf("出现 %d 次传输错误", transportErr)
	}
	if rejected != 0 {
		t.Fatalf("旧代凭据在轮换瞬间/之后被拒绝 %d 次（两代空窗）: %s", rejected, firstRejectMsg)
	}
	if accepted != readers*iterations {
		t.Fatalf("通过数 %d, 期望 %d", accepted, readers*iterations)
	}

	// 并发期间非法凭据必须稳定 401 且不影响轮换状态
	var bogusWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		bogusWG.Add(1)
		go func() {
			defer bogusWG.Done()
			for j := 0; j < 50; j++ {
				r := migrAuthGet(t, srv, migrQueryValues("hash", "v2-bogus"))
				if r.status != http.StatusUnauthorized {
					t.Errorf("非法令牌期望 401, got %d", r.status)
					return
				}
			}
		}()
	}
	bogusWG.Wait()
}

// ---- Bot 命令入口: /password 与 /grace 走真实 dispatch -------------------

type migrReplyRecorder struct {
	mu    sync.Mutex
	texts []string
}

func (r *migrReplyRecorder) send(_ *telegram.NewMessage, src any, _ *telegram.SendOptions, _ ...int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts = append(r.texts, fmt.Sprint(src))
}

func (r *migrReplyRecorder) joined() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.texts, "\n")
}

func migrCommandMessage(text string, uid int64) *telegram.NewMessage {
	return &telegram.NewMessage{
		ID:      1,
		Message: &telegram.MessageObj{Message: text, PeerID: &telegram.PeerUser{UserID: uid}, FromID: &telegram.PeerUser{UserID: uid}},
		Sender:  &telegram.UserObj{ID: uid},
	}
}

func TestMigr_BotCommand_PasswordAndGraceDispatch(t *testing.T) {
	inf, srv, _ := migrSetupInfos(t, &Conf{UserID: 42, Password: "old-pw"})
	rec := &migrReplyRecorder{}

	// 管理员通过 Bot 命令改密码并附带 30s 宽限
	msg := migrCommandMessage("/password bot-new 30s", 42)
	if err := dispatchBotCommand(msg, rec.send, nil); err != nil {
		t.Fatalf("dispatch 返回错误: %v", err)
	}
	reply := rec.joined()
	if !strings.Contains(reply, "密码已更新") || !strings.Contains(reply, "30") {
		t.Fatalf("/password 回复不符合预期: %q", reply)
	}
	cur := inf.Conf.Load()
	if cur.Password != "bot-new" || cur.PreviousPassword != "old-pw" || cur.PasswordGrace != 30*time.Second {
		t.Fatalf("命令轮换状态错误: %+v", cur)
	}
	// 命令轮换后的旧令牌经真实 HTTP 入口可按上一代通过
	r := migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "old-pw")))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")

	// 非管理员的改密码命令被拒绝, 状态不变
	rec2 := &migrReplyRecorder{}
	before := inf.Conf.Load().Password
	if err := dispatchBotCommand(migrCommandMessage("/password hacker-pw 1s", 9999), rec2.send, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec2.joined(), "没有使用此命令的权限") {
		t.Fatalf("非管理员应收到权限提示: %q", rec2.joined())
	}
	if inf.Conf.Load().Password != before {
		t.Fatal("非管理员改密码不应改变配置")
	}

	// /grace 设置默认宽限（duration 文本规范化落盘）
	rec3 := &migrReplyRecorder{}
	if err := dispatchBotCommand(migrCommandMessage("/grace 90s", 42), rec3.send, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec3.joined(), "默认轮换宽限已设置为 1m30s") {
		t.Fatalf("/grace 回复不符合预期: %q", rec3.joined())
	}
	if got := inf.Conf.Load().PasswordGraceText; got != "1m30s" {
		t.Fatalf("宽限文本落盘错误: %q", got)
	}

	// /grace 无参数查看状态
	rec4 := &migrReplyRecorder{}
	if err := dispatchBotCommand(migrCommandMessage("/grace", 42), rec4.send, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec4.joined(), "当前默认密码轮换宽限") {
		t.Fatalf("/grace 查看回复不符合预期: %q", rec4.joined())
	}

	// /password 无参数查看轮换状态（不回显密码）
	rec5 := &migrReplyRecorder{}
	if err := dispatchBotCommand(migrCommandMessage("/password", 42), rec5.send, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec5.joined(), "密码保护已开启") {
		t.Fatalf("/password 无参数回复不符合预期: %q", rec5.joined())
	}
	if strings.Contains(rec5.joined(), "bot-new") {
		t.Fatal("状态回复不应回显当前密码明文")
	}
}

// TestCommand_PasswordExplicitZeroGrace 验证 "/password 新密码 0" 显式指定
// 立即失效时, 即使配置了 600 秒默认宽限, 旧代令牌也必须立刻被拒。
func TestMigr_Command_PasswordExplicitZeroGrace(t *testing.T) {
	inf, srv, _ := migrSetupInfos(t, &Conf{
		UserID: 42, Password: "old-pw", PasswordGraceSeconds: 600,
	})
	rec := &migrReplyRecorder{}
	msg := migrCommandMessage("/password zero-new 0", 42)
	if err := dispatchBotCommand(msg, rec.send, nil); err != nil {
		t.Fatal(err)
	}
	reply := rec.joined()
	if !strings.Contains(reply, "立即失效") {
		t.Fatalf("显式 0 宽限回复应说明立即失效: %q", reply)
	}
	if got := inf.Conf.Load().PasswordGrace; got != 0 {
		t.Fatalf("显式 0 应原样记录, got %v", got)
	}
	// 旧代 v2 立即被拒（原因含宽限）, 新密码当代可用
	r := migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "old-pw")))
	migrAssertDenied(t, r, "宽限")
	r = migrAuthGet(t, srv, migrQueryValues("key", "zero-new"))
	migrAssertOK(t, r, AuthGenerationCurrent, "key")
	// 不带宽限参数时仍使用配置默认（600s）, 旧代在宽限内通过
	rec2 := &migrReplyRecorder{}
	if err := dispatchBotCommand(migrCommandMessage("/password default-new", 42), rec2.send, nil); err != nil {
		t.Fatal(err)
	}
	if got := inf.Conf.Load().PasswordGrace; got != 600*time.Second {
		t.Fatalf("省略宽限应回退配置默认 600s, got %v", got)
	}
	r = migrAuthGet(t, srv, migrQueryValues("hash", signedHash(42, "zero-new")))
	migrAssertOK(t, r, AuthGenerationPrevious, "v2")
}

// TestRotationStatusHelper 直接覆盖状态计算的边界。
func TestMigr_RotationStatusHelper(t *testing.T) {
	now := time.Now()
	rotAt := now.Add(-10 * time.Second)
	c := &Conf{
		PasswordGeneration: 2,
		PreviousPassword:   "p2", PasswordRotatedAt: &rotAt,
		PasswordGrace: 30 * time.Second, DisableLegacyHash: true,
	}
	st := rotationStatusFrom(c, now)
	if !st.PreviousGraceActive || st.Generation != 2 || !st.DisableLegacyHash {
		t.Fatalf("状态计算错误: %+v", st)
	}
	if st.GraceRemainingSeconds < 19 || st.GraceRemainingSeconds > 21 {
		t.Fatalf("剩余秒数异常: %.2f", st.GraceRemainingSeconds)
	}
	c.PasswordGrace = 5 * time.Second
	st = rotationStatusFrom(c, now)
	if st.PreviousGraceActive {
		t.Fatal("已过宽限不应标记 active")
	}
}
