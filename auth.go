package main

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	"github.com/xAmarnath/gogram/telegram"
)

// buildIDs 根据配置重建 IDs 以支持 O(1) 权限查询
func (infos *Infos) buildIDs() {
	infos.Mutex.Lock()
	defer infos.Mutex.Unlock()
	infos.buildIDsLocked(infos.Conf.Load())
}

// buildIDsLocked derives the complete access state from one configuration.
// Callers hold Mutex, including while publishing a replacement configuration.
func (infos *Infos) buildIDsLocked(conf *Conf) {
	infos.IDs = make(map[int64]ID, len(conf.AdminIDs)+len(conf.WhiteIDs)+1)
	setAdmin := func(id int64) {
		if id != 0 {
			infos.IDs[id] = ID{IsAdmin: true, IsWhite: true}
		}
	}
	setAdmin(conf.UserID)
	for _, id := range conf.AdminIDs {
		setAdmin(id)
	}
	for _, id := range conf.WhiteIDs {
		if id != 0 {
			value := infos.IDs[id]
			value.IsWhite = true
			infos.IDs[id] = value
		}
	}
	infos.rebuildHashIndex()
}

// rebuildHashIndex 根据当前 IDs 与“同一份”配置快照重建 hash -> HashEntry
// 反查表, 调用方必须已持有 infos.Mutex 写锁（或在 refreshConf 发布临界区内）。
//
// 索引同时包含当代密码与（仅一代）上一代密码派生的令牌, 并为每条记录打上
// 代际/短 hash 标记; 宽限是否有效不在建表时决定, 而由 verifyAuth 在每次请求时
// 按当前时间判定, 因此宽限到期无需重建索引即可拒绝旧代令牌。
// 碰撞/重复键采用确定性策略: 当代条目先入表且不被覆盖, 同代内 UID 升序、
// 较小 UID 保留（遍历顺序确定, 跨重启结果一致）。
func (infos *Infos) rebuildHashIndex() {
	conf := infos.Conf.Load()
	index := make(map[string]HashEntry, 2*len(infos.IDs)*2)
	uids := make([]int64, 0, len(infos.IDs))
	for uid := range infos.IDs {
		uids = append(uids, uid)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	add := func(hash string, uid int64, generation AuthGeneration, legacy bool) {
		if hash == "" {
			return
		}
		if _, exists := index[hash]; exists {
			return
		}
		index[hash] = HashEntry{UID: uid, Generation: generation, Legacy: legacy}
	}

	// 当代密码: v2 HMAC 令牌始终入表; 六位短 hash 仅在开关未禁用时入表。
	for _, uid := range uids {
		add(signedHash(uid, conf.Password), uid, AuthGenerationCurrent, false)
		if !conf.DisableLegacyHash {
			add(legacyHash(uid, conf.Password), uid, AuthGenerationCurrent, true)
		}
	}
	// 上一代密码: 只保留这一代; 其令牌在宽限期内由 verifyAuth 放行并标记迁移。
	if conf.PreviousPassword != "" {
		for _, uid := range uids {
			add(signedHash(uid, conf.PreviousPassword), uid, AuthGenerationPrevious, false)
			if !conf.DisableLegacyHash {
				add(legacyHash(uid, conf.PreviousPassword), uid, AuthGenerationPrevious, true)
			}
		}
	}
	infos.HashIndex = index
}

func (infos *Infos) isAdmin(id int64) bool {
	infos.Mutex.RLock()
	defer infos.Mutex.RUnlock()
	if value, ok := infos.IDs[id]; ok {
		return value.IsAdmin
	}
	return false
}

// needAdmin 校验发送者是否为管理员, 非管理员自动回复权限提示后返回 false
func (infos *Infos) needAdmin(m *telegram.NewMessage) bool {
	if infos.isAdmin(m.SenderID()) {
		return true
	}
	sendMS(m, "你没有使用此命令的权限", nil, 60)
	return false
}

func (infos *Infos) isWhite(id int64) bool {
	infos.Mutex.RLock()
	defer infos.Mutex.RUnlock()
	if value, ok := infos.IDs[id]; ok {
		return value.IsWhite
	}
	return false
}

// calculateHash signs new links with a versioned 128-bit HMAC token.
func (infos *Infos) calculateHash(userID int64) string {
	return signedHash(userID, infos.Conf.Load().Password)
}

func signedHash(userID int64, password string) string {
	if password == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(password))
	fmt.Fprintf(mac, "tgfilebot:hash:v2:%d", userID)
	return "v2_" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// legacyHash is accepted only while the explicit migration switch permits it.
func legacyHash(userID int64, password string) string {
	if password == "" {
		return ""
	}
	src := md5.Sum([]byte(fmt.Sprintf("%d%s", userID, password)))
	return hex.EncodeToString(src[:])[:6]
}

// checkHash 根据哈希值查找对应的用户 ID, 返回 0 表示未找到
// 通过 HashIndex 反查表 O(1) 查找, 而非每次都对 IDs 做线性扫描。
// 注意: 这里只回答“哈希是否存在/属于谁”, 代际与宽限有效性由 authenticate 判定。
func (infos *Infos) checkHash(hash string) int64 {
	if hash == "" {
		return 0
	}
	infos.Mutex.RLock()
	defer infos.Mutex.RUnlock()
	return infos.HashIndex[hash].UID
}

// checkPass 验证 HTTP 请求中的访问密码或哈希, 是所有受保护 HTTP 入口的统一
// 鉴权兼容入口; 完整的代际/迁移判定见 authenticate 与 verifyAuth。
func checkPass(params url.Values) error {
	result := infos.authenticate(params, time.Now())
	if !result.OK {
		return errors.New(result.Reason)
	}
	return nil
}
