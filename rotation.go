package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AuthGeneration 标识一次鉴权命中的密码代际。
type AuthGeneration string

const (
	// AuthGenerationCurrent 命中当代密码（config.password）签发的凭据。
	AuthGenerationCurrent AuthGeneration = "current"
	// AuthGenerationPrevious 命中上一代密码（config.previousPassword）签发的凭据，
	// 且仅在本次轮换记录的宽限期内成立。
	AuthGenerationPrevious AuthGeneration = "previous"
)

// HashEntry 是 hash 反查表中的一条记录: 该 hash 属于哪个用户、哪一代密码、
// 是否为旧六位 MD5 短 hash。
type HashEntry struct {
	UID        int64          `json:"uid"`
	Generation AuthGeneration `json:"generation"`
	Legacy     bool           `json:"legacy"`
}

// AuthResult 是一次鉴权决策的完整结果。它只描述“哪个凭据、哪一代、是否处于
// 迁移宽限”，绝不包含密码或令牌明文，因此可以安全地写入响应头/响应体/日志。
type AuthResult struct {
	OK             bool           `json:"ok"`
	UID            int64          `json:"uid,omitempty"`
	Generation     AuthGeneration `json:"generation,omitempty"`
	Credential     string         `json:"credential,omitempty"` // key | v2 | legacy-hash | open
	Migrated       bool           `json:"migrated,omitempty"`   // 由上一代在宽限期内放行
	LegacyHash     bool           `json:"legacyHash,omitempty"`
	GraceRemaining time.Duration  `json:"-"`                // 决策时刻上一代剩余宽限
	Reason         string         `json:"reason,omitempty"` // 失败原因（沿用既有中文错误）
}

// graceRemainingSeconds 以保留两位小数的秒数返回剩余宽限，供 JSON/响应头观察。
func (a AuthResult) GraceRemainingSeconds() float64 {
	if a.GraceRemaining <= 0 {
		return 0
	}
	return float64(a.GraceRemaining.Seconds())
}

// parseGraceDuration 解析宽限时长配置/命令参数:
//   - Go duration 文本: "30s"、"2m"、"1h"、"90s"（time.ParseDuration）
//   - 纯非负整数: 按分钟解释（便于 /grace 30 这类简写与配置）
//
// 0 或 "0s" 表示立即失效。
func parseGraceDuration(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("宽限时长为空")
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d < 0 {
			return 0, errors.New("宽限时长不能为负数")
		}
		return d, nil
	}
	if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
		return time.Duration(n) * time.Minute, nil
	}
	return 0, fmt.Errorf("无法解析宽限时长 %q: 支持如 30s、10m、1h 或纯数字（分钟）", raw)
}

// configuredGraceDuration 解析配置文件中为“下一次轮换”配置的默认宽限。
// 优先级: passwordGrace 文本 > passwordGraceSeconds > passwordGraceMinutes。
// 任何缺失/非法值都回退为 0（立即失效），避免因配置错误意外延长旧令牌寿命。
func configuredGraceDuration(c *Conf) time.Duration {
	if c == nil {
		return 0
	}
	if strings.TrimSpace(c.PasswordGraceText) != "" {
		if d, err := parseGraceDuration(c.PasswordGraceText); err == nil {
			return d
		}
	}
	if c.PasswordGraceSeconds > 0 {
		return time.Duration(c.PasswordGraceSeconds) * time.Second
	}
	if c.PasswordGraceMinutes > 0 {
		return time.Duration(c.PasswordGraceMinutes) * time.Minute
	}
	return 0
}

// previousGraceState 依据轮换记录的绝对起始时刻与宽限时长，判断上一代在 now
// 时刻是否仍在宽限期内，并返回剩余时间。使用绝对时间戳计算，因此进程重启后
// 剩余时间按真实经过时间继续，不会重置或延长。
func previousGraceState(c *Conf, now time.Time) (active bool, remaining time.Duration) {
	if c == nil || c.PreviousPassword == "" || c.PasswordRotatedAt == nil || c.PasswordGrace <= 0 {
		return false, 0
	}
	expiry := c.PasswordRotatedAt.Add(c.PasswordGrace)
	remaining = expiry.Sub(now)
	if remaining > 0 {
		return true, remaining
	}
	return false, 0
}

// credentialName returns a short credential kind label for a hash entry.
func credentialName(entry HashEntry) string {
	if entry.Legacy {
		return "legacy-hash"
	}
	return "v2"
}

// isLegacyShortHash 判断凭据是否具有旧六位 MD5 短 hash 的形态（6 位十六进制）。
// v2 令牌以 "v2_" 开头且长度远大于 6, 不会被误判。
func isLegacyShortHash(hash string) bool {
	if len(hash) != 6 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// parseCommandGrace parses the optional trailing grace argument of
// "/password <新密码> <宽限>". Unlike parseGraceDuration it requires an
// explicit duration unit (or the special value 0), so a password that happens
// to end with a bare number is never mistaken for a grace value.
func parseCommandGrace(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "0" || strings.EqualFold(raw, "0s") {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("宽限时长格式错误 %q: 请使用如 30s、10m、1h 或 0", raw)
	}
	if d < 0 {
		return 0, errors.New("宽限时长不能为负数")
	}
	return d, nil
}

// splitPasswordCommand splits "/password" arguments into the password (which
// may contain spaces) and an optional trailing grace token. Only the final
// whitespace-delimited token is considered as a grace override.
func splitPasswordCommand(content string) (password string, graceText string) {
	content = strings.TrimSpace(content)
	if idx := strings.LastIndexAny(content, " \t\r\n"); idx >= 0 {
		head := strings.TrimSpace(content[:idx])
		tail := strings.TrimSpace(content[idx+1:])
		if head != "" && tail != "" {
			if _, err := parseCommandGrace(tail); err == nil {
				return head, tail
			}
		}
	}
	return content, ""
}

// hashEntryLabel renders the generation/kind of a hash entry for admin replies.
func hashEntryLabel(entry HashEntry) string {
	switch entry.Generation {
	case AuthGenerationPrevious:
		if entry.Legacy {
			return "上一代密码的六位短 hash（宽限迁移）"
		}
		return "上一代密码签发的 v2 令牌（宽限迁移）"
	case AuthGenerationCurrent:
		if entry.Legacy {
			return "当代密码的六位短 hash"
		}
		return "当代密码签发的 v2 令牌"
	default:
		return "未知代际令牌"
	}
}

// verifyAuth 是与并发/时钟无关的纯鉴权决策函数: 输入是“同一份”配置快照以及
// 由该快照重建的 hash 索引、请求参数和决策时刻。所有时间判断都使用传入的 now,
// 使边界行为可确定性测试；调用方负责保证 conf 与 index 来自同一发布快照。
//
// 一致性保证: 一次调用只读取一个 conf 指针与一个 index map, 轮换发布是整体替换
// （atomic 指针 + 互斥锁），因此并发轮换瞬间的校验要么完整看到旧代（旧密码即当代），
// 要么完整看到新代（新密码当代 + 旧密码上一代宽限），不存在两代都不认的空窗；
// 过期判断每次都用当前 now 重新计算，已过期的旧代令牌不会因读到历史快照而放行。
func verifyAuth(c *Conf, index map[string]HashEntry, params url.Values, now time.Time) AuthResult {
	if c == nil {
		return AuthResult{Reason: "服务配置未加载"}
	}
	// 未设置密码时保持改造前行为: 鉴权完全放开。
	if c.Password == "" {
		return AuthResult{OK: true, Generation: AuthGenerationCurrent, Credential: "open"}
	}

	hash := params.Get("hash")
	key := params.Get("key")
	graceActive, graceRemaining := previousGraceState(c, now)

	// 1) 明文 key: 当代密码始终有效；上一代密码仅在宽限期内有效。
	if key != "" {
		if key == c.Password {
			return AuthResult{OK: true, Generation: AuthGenerationCurrent, Credential: "key"}
		}
		if c.PreviousPassword != "" && key == c.PreviousPassword && graceActive {
			return AuthResult{
				OK: true, Generation: AuthGenerationPrevious, Credential: "key",
				Migrated: true, GraceRemaining: graceRemaining,
			}
		}
		return AuthResult{Reason: "无效的密码"}
	}

	// 2) hash 令牌（v2 HMAC 或旧六位 MD5）。
	if hash != "" {
		// disableLegacyHash 是硬开关: 无论是否处于宽限期、索引中是否残留旧条目,
		// 六位短 hash 一律拒绝；只认 v2 令牌与明文 key。按形态在查索引前拦截,
		// 使“启动配置即开启开关”时也能给出明确的禁用原因。
		if c.DisableLegacyHash && isLegacyShortHash(hash) {
			return AuthResult{Reason: "旧版六位哈希已被 disableLegacyHash 禁用"}
		}
		entry, ok := index[hash]
		if !ok || entry.UID == 0 {
			return AuthResult{Reason: "无效的哈希"}
		}
		if entry.Legacy && c.DisableLegacyHash {
			return AuthResult{Reason: "旧版六位哈希已被 disableLegacyHash 禁用"}
		}
		switch entry.Generation {
		case AuthGenerationCurrent:
			return AuthResult{
				OK: true, UID: entry.UID, Generation: AuthGenerationCurrent,
				Credential: credentialName(entry), LegacyHash: entry.Legacy,
			}
		case AuthGenerationPrevious:
			if !graceActive {
				return AuthResult{Reason: "上一代令牌宽限期已结束"}
			}
			return AuthResult{
				OK: true, UID: entry.UID, Generation: AuthGenerationPrevious,
				Credential: credentialName(entry), LegacyHash: entry.Legacy,
				Migrated: true, GraceRemaining: graceRemaining,
			}
		default:
			return AuthResult{Reason: "无效的哈希"}
		}
	}

	return AuthResult{Reason: "您没有权限访问此链接"}
}

// authenticate 在全局锁保护下读取一对一致的配置快照/索引并完成鉴权。
// 读者持 RLock 期间, refreshConf 的发布临界区（写 Lock + 原子替换）无法插入,
// 因此 conf 与 HashIndex 必然同代。
func (infos *Infos) authenticate(params url.Values, now time.Time) AuthResult {
	infos.Mutex.RLock()
	defer infos.Mutex.RUnlock()
	return verifyAuth(infos.Conf.Load(), infos.HashIndex, params, now)
}

// lookupHash 返回 hash 索引条目（供 /check 等管理命令使用）。
func (infos *Infos) lookupHash(hash string) (HashEntry, bool) {
	if hash == "" {
		return HashEntry{}, false
	}
	infos.Mutex.RLock()
	defer infos.Mutex.RUnlock()
	entry, ok := infos.HashIndex[hash]
	return entry, ok
}

// RotatePassword 执行一次可控的密码代际轮换。
//
// 轮换语义:
//   - 当前密码成为唯一保留的“上一代密码”，更早的代际被覆盖丢弃（不无限累积）;
//   - 记录本次轮换的绝对起始时间与宽限时长（graceOverride>0 时优先, 否则取配置默认）;
//   - 新密码成为当代密码, 此后新生成的链接只使用新密码/新令牌。
//
// 持久化顺序复用 refreshConf: 先把包含新密码与轮换状态的完整快照原子写入
// config.json（临时文件 + fsync + rename）, 成功后才原子发布内存快照并重建索引。
// 因此落盘失败时本方法返回错误, 内存中的密码与令牌状态保持轮换前原样,
// 不会出现“内存已换、磁盘未换”导致重启后旧令牌复活。
func (infos *Infos) RotatePassword(newPassword string, grace time.Duration) error {
	newPassword = strings.TrimSpace(newPassword)
	if newPassword == "" {
		return errors.New("新密码不能为空")
	}
	if grace < 0 {
		grace = 0
	}
	rotatedAt := time.Now()
	return infos.refreshConf(func(c *Conf) {
		// grace 由调用方解析: 未显式给出宽限时传 configuredGraceDuration(c),
		// 显式给出 0 时原样记录 0（旧代立即失效）, 核心不再对 0 做默认回退。
		// 仅保留一代: 旧的 PreviousPassword（更早一代）在此被当前密码覆盖。
		c.PreviousPassword = c.Password
		c.PasswordRotatedAt = &rotatedAt
		c.PasswordGrace = grace
		c.PasswordGeneration++
		c.Password = newPassword
	})
}

// RotationStatus 是根状态接口观察到的轮换快照（不含任何密码明文）。
type RotationStatus struct {
	Generation            int64      `json:"generation"`
	HasPrevious           bool       `json:"hasPreviousGeneration"`
	PreviousGraceActive   bool       `json:"previousGraceActive"`
	GraceSeconds          float64    `json:"graceSeconds"`
	GraceRemainingSeconds float64    `json:"graceRemainingSeconds"`
	DisableLegacyHash     bool       `json:"disableLegacyHash"`
	RotatedAt             *time.Time `json:"rotatedAt,omitempty"`
}

// rotationStatusFrom 从一份配置快照计算当前轮换状态。
func rotationStatusFrom(c *Conf, now time.Time) RotationStatus {
	status := RotationStatus{
		Generation:        c.PasswordGeneration,
		HasPrevious:       c.PreviousPassword != "",
		DisableLegacyHash: c.DisableLegacyHash,
		RotatedAt:         c.PasswordRotatedAt,
		GraceSeconds:      c.PasswordGrace.Seconds(),
	}
	if active, remaining := previousGraceState(c, now); active {
		status.PreviousGraceActive = true
		status.GraceRemainingSeconds = remaining.Seconds()
	}
	return status
}

// writeAuthHeaders 把迁移状态写入 HTTP 响应头, 使任何受保护入口（/link、
// /stream、/list 等）的响应都能让客户端/排查者区分凭据来自当代还是上一代。
// 必须在响应头首次写出之前调用（handleParams 在鉴权成功后立即调用）。
func writeAuthHeaders(w http.ResponseWriter, auth AuthResult) {
	if w == nil || !auth.OK {
		return
	}
	h := w.Header()
	h.Set("X-Auth-Generation", string(auth.Generation))
	h.Set("X-Auth-Credential", auth.Credential)
	if auth.LegacyHash {
		h.Set("X-Auth-Legacy-Hash", "1")
	}
	if auth.Migrated {
		h.Set("X-Auth-Migration", "previous-generation-grace")
		h.Set("X-Auth-Previous-Generation", "1")
		h.Set("X-Auth-Grace-Remaining-Seconds", strconv.FormatFloat(auth.GraceRemaining.Seconds(), 'f', 3, 64))
	}
}

// authCheckResponse 是 /authcheck 的 JSON 观测体。
type authCheckResponse struct {
	OK                    bool    `json:"ok"`
	Generation            string  `json:"generation,omitempty"`
	Credential            string  `json:"credential,omitempty"`
	Migrated              bool    `json:"migrated,omitempty"`
	LegacyHash            bool    `json:"legacyHash,omitempty"`
	GraceRemainingSeconds float64 `json:"graceRemainingSeconds,omitempty"`
	Error                 string  `json:"error,omitempty"`
	ServerTime            string  `json:"serverTime"`
}

// handleAuthCheck 是与所有受保护接口共用同一鉴权核心的诊断入口: 用真实 HTTP
// 请求观察令牌代际与宽限状态, 无需访问 Telegram 或媒体数据。
func handleAuthCheck(w http.ResponseWriter, r *http.Request) {
	if !requireHTTPMethod(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	now := time.Now()
	auth := infos.authenticate(r.URL.Query(), now)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	resp := authCheckResponse{ServerTime: now.Format(time.RFC3339Nano)}
	if !auth.OK {
		resp.Error = auth.Reason
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	resp.OK = true
	resp.Generation = string(auth.Generation)
	resp.Credential = auth.Credential
	resp.Migrated = auth.Migrated
	resp.LegacyHash = auth.LegacyHash
	resp.GraceRemainingSeconds = auth.GraceRemainingSeconds()
	writeAuthHeaders(w, auth)
	_ = json.NewEncoder(w).Encode(resp)
}
