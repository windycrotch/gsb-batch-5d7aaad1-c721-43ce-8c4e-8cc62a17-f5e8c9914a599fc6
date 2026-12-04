// Package service содержит интерфейсы прикладных сервисов — абстракции
// инфраструктурного слоя (безопасность, почта и т.д.).
// Реализации находятся в internal/infrastructure/.
package service

import (
	"context"
	"crypto/ed25519"
	"time"
)

// SecurityService — интерфейс сервиса безопасности (JWT, шифрование email,
// хэширование паролей, TOTP, MasterKey), реализуется *exam.Exam.
type SecurityService interface {
	AddRegUser(respId uint64) (string, error)
	DecryptPassword(respId uint64, key string) (string, error)
	HashPassword(plain string) (string, error)
	VerifyPassword(storedHash, plain string) bool
	EncryptEmail(email string) (string, error)
	DecryptEmailIfNeeded(raw string) (string, error)
	EmailHMAC(email string) string
	DecryptEmailInJSON(raw []byte, path string) ([]byte, error)
	GenerateAccessToken(userId uint64, respId uint64) (sta, lta string, err error)
	// GenerateAccessTokenWithSession выдаёт пару токенов с привязкой к эпохе
	// сессии sessionID (claim "sid"), открытой через BeginUserSession.
	GenerateAccessTokenWithSession(userId uint64, respId uint64, sessionID string) (sta, lta string, err error)
	GetMailConfirmationToken(userId uint64, email string) (string, error)
	ParseMailConfirmationToken(tokenString string) (uint64, string, error)
	ParseAuthToken(tokenString *string) (*uint64, *uint64, error)
	VerifyAccessToken(tokenString string) (uint64, uint64, error)
	// VerifyAccessTokenContext — полная проверка токена с проверкой отзыва
	// (строгий blacklist + эпоха сессии). Возвращает также sid.
	VerifyAccessTokenContext(ctx context.Context, tokenString string) (userId, respId uint64, sessionID string, err error)
	// VerifyRefreshToken — проверка refresh-токена при ротации (без строгого
	// blacklist; grace-period blacklist проверяется вызывающим). Эпоха сессии
	// проверяется, поэтому logout отзывает и refresh-токен.
	VerifyRefreshToken(ctx context.Context, tokenString string) (userId, respId uint64, sessionID string, err error)
	BlacklistToken(ctx context.Context, token string, expiration time.Duration) error
	IsBlacklisted(ctx context.Context, token string) (bool, error)
	// BeginUserSession открывает новую эпоху сессии и публикует sid в Redis.
	// shared=false означает режим только локального кэша (Redis недоступен).
	BeginUserSession(ctx context.Context, userId uint64) (sessionID string, shared bool, err error)
	// TouchUserSession продлевает TTL эпохи сессии при ротации refresh-токена.
	TouchUserSession(ctx context.Context, userId uint64, sessionID string) error
	// TerminateUserSession завершает сессию: отзывает токены, удаляет
	// session:active и masterkey из Redis и чистит локальные кэши.
	TerminateUserSession(ctx context.Context, userId uint64, tokens []string) (shared bool, err error)
	// RedisShared — последнее известное состояние общего Redis-слоя.
	RedisShared() bool
	GetTimeCreatedSessionKey() string
	SetNewSessionKey() error
	// TOTP
	GenerateTOTPSecret(accountName string) (secret, uri string, err error)
	EncryptTOTPSecret(secret string) (string, error)
	ValidateTOTPCode(encryptedSecret, code string) bool
	// MasterKey
	GenerateAndWrapMasterKey(userId uint64, password string) (rawB64, encMK, wrapSalt string, err error)
	WrapMasterKey(rawB64, password string) (encMK, wrapSalt string, err error)
	LoadMasterKey(userId uint64, password, encMK, wrapSalt string) error
	GetMasterKey(userId uint64) ([32]byte, bool)
	RefreshMasterKeyTTL(userId uint64) error
	// Widget methods
	WidgetNewToken(userID uint64, respID uint64, origin string, expired time.Duration) (string, error)
	GenerateEd25519KeyPair() (ed25519.PublicKey, ed25519.PrivateKey, error)
}

// MailerService — интерфейс почтового сервиса, реализуется *smtp.SMTP.
type MailerService interface {
	SendConfirmMail(lang, recMail, link string) error
	SendResetPasswordMail(lang, recipient, resetToken string) error
	SendCarpinteroVerification(userId uint64, message string) error
	SendNotificationMail(userId uint64, recipient, msg string) error
}
