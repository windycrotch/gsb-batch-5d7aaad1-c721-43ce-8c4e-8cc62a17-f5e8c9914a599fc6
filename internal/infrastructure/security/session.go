package exam

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"air_orchestrator/internal/config"

	"github.com/golang-jwt/jwt/v4"
	"github.com/ikermy/air-logger/v2/pkg/logger"
	goredis "github.com/redis/go-redis/v9"
)

// Ключи Redis для состояния сессий и MasterKey.
// TTL у каждой группы ключей свой (см. config):
//   - masterkey:<uid>          — config.MasterKeyRedisTTL (24h, кэш MasterKey)
//   - session:active:<uid>      — config.RefreshTokenTTL (7d, эпоха сессии,
//     должна переживать самый долгоживущий токен — refresh/LTA)
//   - tokens_blacklist:<token>  — оставшееся время жизни конкретного токена
const (
	masterKeyRedisKeyPrefix = "masterkey:"
	sessionActiveKeyPrefix  = "session:active:"
	tokenBlacklistKeyPrefix = "tokens_blacklist:"
)

// ErrSessionRevoked возвращается, когда токен принадлежит завершённой сессии
// или отозван конкретный токен. Middleware маппит его в 401.
var ErrSessionRevoked = errors.New("session revoked")

func masterKeyRedisKey(userID uint64) string {
	return masterKeyRedisKeyPrefix + strconv.FormatUint(userID, 10)
}

func sessionActiveRedisKey(userID uint64) string {
	return sessionActiveKeyPrefix + strconv.FormatUint(userID, 10)
}

func tokenBlacklistRedisKey(token string) string {
	return tokenBlacklistKeyPrefix + token
}

// newSessionID генерирует криптографически случайный идентификатор эпохи
// сессии (192 бит). Он вшивается в JWT (claim "sid") и публикуется в Redis,
// поэтому сравнение sid не зависит от точности часов и порядка операций.
func newSessionID() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("генерация session id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// noteRedisOK помечает общий Redis-слой как доступный.
func (e *Exam) noteRedisOK() {
	e.redisHealthy.Store(true)
}

// noteRedisFailure помечает Redis как недоступный; деградация отражается
// в ответах login/logout через RedisShared().
func (e *Exam) noteRedisFailure() {
	e.redisHealthy.Store(false)
}

// RedisShared сообщает, настроен ли общий Redis и была ли последняя операция
// успешной. Это лучший доступный сигнал о режиме работы (shared vs local-only).
func (e *Exam) RedisShared() bool {
	return e.redisCli != nil && e.redisHealthy.Load()
}

// BeginUserSession открывает новую эпоху сессии для пользователя:
//   - sid всегда сохраняется в локальной карте activeSessions (fallback при
//     недоступности Redis и для мгновенной инвалидации на этом инстансе);
//   - sid публикуется в Redis с TTL = RefreshTokenTTL, чтобы все инстансы
//     могли проверять принадлежность токена текущей сессии.
//
// Возвращает sid и shared=true, если общий Redis принял запись. При сбое
// Redis login не должен падать: вызывающий слой получает shared=false и
// обязан явно сообщить клиенту о режиме только локального кэша.
func (e *Exam) BeginUserSession(ctx context.Context, userID uint64) (sessionID string, shared bool, err error) {
	sid, err := newSessionID()
	if err != nil {
		return "", false, err
	}
	e.activeSessions.Store(userID, sid)

	if e.redisCli == nil {
		e.redisHealthy.Store(false)
		return sid, false, nil
	}

	if err := e.redisCli.Set(ctx, sessionActiveRedisKey(userID), []byte(sid), config.RefreshTokenTTL); err != nil {
		e.noteRedisFailure()
		return sid, false, nil
	}
	e.noteRedisOK()
	return sid, true, nil
}

// TerminateUserSession выполняет полное завершение сессии пользователя:
//  1. немедленно заносит предъявленные токены (access из заголовка и refresh
//     из куки) в строгий blacklist с TTL = оставшееся время жизни токена;
//  2. удаляет общий ключ активной сессии в Redis — все инстансы начнут
//     отклонять ранее выданные токены (отсутствие/несовпадение sid);
//  3. удаляет общий Redis-копию MasterKey (ключ masterkey:<uid>);
//  4. всегда очищает локальные кэши (activeSessions и masterKeyCache) —
//     это гарантирует инвалидацию на текущем инстансе даже при недоступном
//     Redis (режим local-only).
//
// Ошибки Redis не возвращаются как фатальные: logout обязан завершиться
// успешно и в деградационном режиме. shared=false указывает, что общий слой
// не был очищен (клиент/наблюдатель может увидеть это в ответе).
func (e *Exam) TerminateUserSession(ctx context.Context, userID uint64, tokens []string) (shared bool, err error) {
	// 1. Строгий blacklist конкретных токенов.
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		ttl := e.tokenRemainingTTL(tok)
		if blErr := e.blacklistTokenImmediate(ctx, tok, ttl); blErr != nil {
			// Blacklist недоступен — пользовательская эпоха всё равно будет
			// отозвана через локальную карту и ключ сессии в Redis.
			logger.Warn("Logout: не удалось добавить токен в blacklist: %v", blErr)
		}
	}

	// 2–3. Общее состояние в Redis.
	if e.redisCli != nil {
		if delErr := e.redisCli.Del(ctx, sessionActiveRedisKey(userID)); delErr != nil {
			e.noteRedisFailure()
			logger.Warn("Logout: не удалось удалить session:active:%d из Redis: %v", userID, delErr)
		} else {
			shared = true
			e.noteRedisOK()
		}

		if delErr := e.redisCli.Del(ctx, masterKeyRedisKey(userID)); delErr != nil {
			e.noteRedisFailure()
			logger.Warn("Logout: не удалось удалить masterkey:%d из Redis: %v", userID, delErr)
		} else {
			e.noteRedisOK()
		}
	}

	// 4. Локальная очистка — единственная гарантия в режиме деградации.
	e.activeSessions.Delete(userID)
	e.masterKeyCache.Delete(userID)

	return shared, nil
}

// blacklistTokenImmediate записывает токен в blacklist без grace-period.
// В отличие от IsBlacklisted (который нужен для ротации refresh-токенов),
// проверка в auth-middleware строгая: наличие ключа = токен отозван немедленно.
func (e *Exam) blacklistTokenImmediate(ctx context.Context, token string, ttl time.Duration) error {
	if e.redisCli == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = config.AccessTokenTTL
	}
	key := tokenBlacklistRedisKey(token)
	now := strconv.FormatInt(time.Now().Unix(), 10)
	return e.redisCli.Set(ctx, key, []byte(now), ttl)
}

// tokenRemainingTTL оценивает оставшееся время жизни токена по claim exp.
// Подпись здесь не проверяется (TTL нужен только для срока хранения
// blacklist-записи; аутентичность токена проверяется отдельно).
func (e *Exam) tokenRemainingTTL(token string) time.Duration {
	claims := &AuthToken{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return config.AccessTokenTTL
	}
	if claims.ExpiresAt == nil {
		return config.AccessTokenTTL
	}
	ttl := time.Until(claims.ExpiresAt.Time)
	if ttl <= 0 {
		return time.Second
	}
	if ttl > config.RefreshTokenTTL {
		ttl = config.RefreshTokenTTL
	}
	return ttl
}

// verifySessionState проверяет отзыв токена: строгий blacklist (опционально)
// и эпоху сессии по sid. Пустой sid — legacy-токен без механизма сессий:
// для него действует только валидность JWT и blacklist.
func (e *Exam) verifySessionState(ctx context.Context, claims *AuthToken, token string, checkBlacklist bool) error {
	if checkBlacklist {
		revoked, err := e.isTokenBlacklistedStrict(ctx, token)
		if err != nil {
			// Ошибка Redis не должна вести к fail-open по blacklist здесь:
			// ниже всё равно проверяется эпоха сессии (и локальный fallback).
			logger.Warn("Auth: ошибка проверки blacklist токена: %v", err)
		} else if revoked {
			return fmt.Errorf("%w: токен отозван", ErrSessionRevoked)
		}
	}

	sid := claims.Sid
	if sid == "" {
		return nil
	}
	return e.checkActiveSession(ctx, claims.UserId, sid)
}

// isTokenBlacklistedStrict — строгая проверка наличия ключа blacklist
// (без 10-секундного grace period из IsBlacklisted).
func (e *Exam) isTokenBlacklistedStrict(ctx context.Context, token string) (bool, error) {
	if e.redisCli == nil {
		return false, nil
	}
	_, err := e.redisCli.Get(ctx, tokenBlacklistRedisKey(token))
	if err != nil {
		if isRedisMissingErr(err) {
			return false, nil
		}
		e.noteRedisFailure()
		return false, err
	}
	return true, nil
}

// checkActiveSession сверяет sid токена с текущей эпохой сессии пользователя.
// Авторитетный источник — Redis (общий для всех инстансов). При недоступности
// Redis используется локальная карта activeSessions (режим деградации).
// Отсутствие ключа в Redis означает завершённую сессию → отказ (fail-closed).
func (e *Exam) checkActiveSession(ctx context.Context, userID uint64, sid string) error {
	if e.redisCli != nil {
		raw, err := e.redisCli.Get(ctx, sessionActiveRedisKey(userID))
		if err == nil {
			e.noteRedisOK()
			if string(raw) != sid {
				return fmt.Errorf("%w: эпоха сессии не совпадает", ErrSessionRevoked)
			}
			// Прогреваем локальную карту, чтобы при последующем сбое Redis
			// этот инстанс мог обслуживать сессию в local-only режиме.
			e.activeSessions.Store(userID, sid)
			return nil
		}
		if isRedisMissingErr(err) {
			// Redis ответил, но записи сессии нет — logout уже выполнен.
			e.noteRedisOK()
			return fmt.Errorf("%w: запись сессии отсутствует", ErrSessionRevoked)
		}
		// Сетевая ошибка/недоступность — деградация на локальное состояние.
		e.noteRedisFailure()
		logger.Warn("Auth: Redis недоступен при проверке сессии user=%d: %v — локальный fallback", userID, err)
	}

	if v, ok := e.activeSessions.Load(userID); ok {
		if localSID, _ := v.(string); localSID == sid {
			return nil
		}
		return fmt.Errorf("%w: локальная эпоха сессии не совпадает", ErrSessionRevoked)
	}
	return fmt.Errorf("%w: активная локальная сессия отсутствует", ErrSessionRevoked)
}

// TouchUserSession продлевает эпоху сессии после ротации refresh-токена:
// перезаписывает тот же sid с полным TTL RefreshTokenTTL и прогревает
// локальную карту на текущем инстансе. Ошибка Redis не фатальна: ротация
// токенов уже состоялась, а локальный fallback продолжит работать.
func (e *Exam) TouchUserSession(ctx context.Context, userID uint64, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	e.activeSessions.Store(userID, sessionID)
	if e.redisCli == nil {
		e.redisHealthy.Store(false)
		return nil
	}
	if err := e.redisCli.Set(ctx, sessionActiveRedisKey(userID), []byte(sessionID), config.RefreshTokenTTL); err != nil {
		e.noteRedisFailure()
		return err
	}
	e.noteRedisOK()
	return nil
}

// sessionAlive сообщает, есть ли у пользователя живая сессия, и используется
// для гейтирования чтения MasterKey из кэша. Это не даёт после logout
// прочитать ключ из устаревшей локальной копии или из Redis.
func (e *Exam) sessionAlive(ctx context.Context, userID uint64) bool {
	if e.redisCli != nil {
		raw, err := e.redisCli.Get(ctx, sessionActiveRedisKey(userID))
		if err == nil {
			e.noteRedisOK()
			return len(raw) > 0
		}
		if isRedisMissingErr(err) {
			e.noteRedisOK()
			return false
		}
		e.noteRedisFailure()
	}
	if v, ok := e.activeSessions.Load(userID); ok {
		if s, _ := v.(string); s != "" {
			return true
		}
	}
	return false
}

// loadMasterKeyFromRedis читает и расшифровывает общую копию MasterKey.
func (e *Exam) loadMasterKeyFromRedis(ctx context.Context, userID uint64) ([32]byte, error) {
	if e.redisCli == nil {
		return [32]byte{}, fmt.Errorf("RedisClient не инициирован")
	}
	data, err := e.redisCli.Get(ctx, masterKeyRedisKey(userID))
	if err != nil {
		if !isRedisMissingErr(err) {
			e.noteRedisFailure()
		}
		return [32]byte{}, err
	}
	return e.decryptMasterKeyFromRedis(string(data))
}

// isRedisMissingErr распознаёт ответ "ключ не найден" как от конкретного
// go-redis клиента, так и от тестовых обёрток/фейков.
func isRedisMissingErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, goredis.Nil) {
		return true
	}
	return strings.Contains(err.Error(), "redis: nil")
}
