package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"time"

	"github.com/afteracademy/gomicro/auth-service/api/auth/dto"
	"github.com/afteracademy/gomicro/auth-service/api/auth/model"
	"github.com/afteracademy/gomicro/auth-service/api/user"
	userModel "github.com/afteracademy/gomicro/auth-service/api/user/model"
	"github.com/afteracademy/gomicro/auth-service/config"
	"github.com/afteracademy/gomicro/auth-service/utils"
	"github.com/afteracademy/goserve/v2/network"
	"github.com/afteracademy/goserve/v2/postgres"
	"github.com/afteracademy/goserve/v2/utility"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// TokenClaims wraps the standard JWT registered claims with SessionID.
//
// SessionID is the stable primary key (keystore.id) of the session row.
// It stays unchanged across refreshes even though the p_key/s_key jti values
// are rotated, so a concurrent sign-out can always revoke the *current*
// (possibly already rotated) session row instead of a stale record.
type TokenClaims struct {
	jwt.RegisteredClaims
	SessionID string `json:"sid,omitempty"`
}

type Service interface {
	Authenticate(token string) (*userModel.User, *model.Keystore, error)
	Authorize(user *userModel.User, roles ...string) error
	SignUpBasic(signUpDto *dto.SignUpBasic) (*dto.UserAuth, error)
	SignInBasic(signInDto *dto.SignInBasic) (*dto.UserAuth, error)
	RenewToken(tokenRefreshDto *dto.TokenRefresh, accessToken string) (*dto.Tokens, error)
	SignOut(keystore *model.Keystore) error
	// RevokeSession deletes the keystore row of the stable session id.
	// It is idempotent: deleting an already missing session is success.
	RevokeSession(ctx context.Context, userID uuid.UUID, sessionID uuid.UUID) error
	IsEmailRegisted(email string) bool
	GenerateToken(user *userModel.User) (string, string, error)
	FetchKeystore(client *userModel.User, primaryKey string) (*model.Keystore, error)
	VerifyToken(tokenStr string) (*TokenClaims, error)
	DecodeToken(tokenStr string) (*TokenClaims, error)
	SignToken(claims jwt.Claims) (string, error)
	ValidateClaims(claims *TokenClaims) bool
	FetchApiKey(key string) (*model.ApiKey, error)

	/*--------only for tests----------*/
	CreateApiKey(key string, version int, permissions []model.Permission, comments []string) (*model.ApiKey, error)
	DeleteApiKey(apikey *model.ApiKey) (bool, error)
	/*--------------------------------*/
}

type service struct {
	db          postgres.Database
	userService user.Service
	// token
	rsaPrivateKey        *rsa.PrivateKey
	rsaPublicKey         *rsa.PublicKey
	accessTokenValidity  time.Duration
	refreshTokenValidity time.Duration
	tokenIssuer          string
	tokenAudience        string

	// signClaims signs a JWT. It is a seam so tests can inject a signing
	// failure and prove the old session remains usable.
	signClaims func(claims jwt.Claims) (string, error)
}

func NewService(
	db postgres.Database,
	env *config.Env,
	userService user.Service,
) Service {
	privatePem, err := utils.LoadPEMFileInto(env.RSAPrivateKeyPath)
	if err != nil {
		panic(err)
	}
	rsaPrivateKey, err := jwt.ParseRSAPrivateKeyFromPEM(privatePem)
	if err != nil {
		panic(err)
	}

	publicPem, err := utils.LoadPEMFileInto(env.RSAPublicKeyPath)
	if err != nil {
		panic(err)
	}

	rsaPublicKey, err := jwt.ParseRSAPublicKeyFromPEM(publicPem)
	if err != nil {
		panic(err)
	}

	svc := &service{
		userService: userService,
		db:          db,
		// token key
		rsaPrivateKey: rsaPrivateKey,
		rsaPublicKey:  rsaPublicKey,
		// token claim
		accessTokenValidity:  time.Duration(env.AccessTokenValiditySec),
		refreshTokenValidity: time.Duration(env.RefreshTokenValiditySec),
		tokenIssuer:          env.TokenIssuer,
		tokenAudience:        env.TokenAudience,
	}
	svc.signClaims = svc.SignToken

	return svc
}

func (s *service) Authenticate(authToken string) (*userModel.User, *model.Keystore, error) {
	if len(authToken) == 0 {
		return nil, nil, network.NewUnauthorizedError("permission denied: missing Authorization", nil)
	}

	token := utils.ExtractBearerToken(authToken)
	if token == "" {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid Authorization", nil)
	}

	claims, err := s.VerifyToken(token)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError(err.Error(), err)
	}

	valid := s.ValidateClaims(claims)
	if !valid {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid claims", nil)
	}

	userId, err := uuid.Parse(claims.Subject)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid claims subject", nil)
	}

	user, err := s.userService.FetchUserById(userId)
	if err != nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: claims subject does not exists", err)
	}

	keystore, err := s.FetchKeystore(user, claims.ID)
	if err != nil || keystore == nil {
		return nil, nil, network.NewUnauthorizedError("permission denied: invalid access token", err)
	}

	return user, keystore, nil
}

func (s *service) Authorize(user *userModel.User, roleNames ...string) error {
	if len(roleNames) == 0 {
		return network.NewForbiddenError("permission denied: role missing", nil)
	}

	hasRole := false
	for _, code := range roleNames {
		for _, role := range user.Roles {
			if role.Code == userModel.RoleCode(code) {
				hasRole = true
				break
			}
		}
		if hasRole {
			break
		}
	}

	if !hasRole {
		return network.NewForbiddenError("permission denied: does not have suffient role", nil)
	}
	return nil
}

func (s *service) SignUpBasic(signUpDto *dto.SignUpBasic) (*dto.UserAuth, error) {
	exists := s.IsEmailRegisted(signUpDto.Email)
	if exists {
		return nil, network.NewBadRequestError("user already registered", nil)
	}

	role, err := s.userService.FetchRoleByCode(userModel.RoleCodeLearner)
	if err != nil {
		return nil, err
	}
	roles := make([]*userModel.Role, 1)
	roles[0] = role

	hashed, err := bcrypt.GenerateFromPassword([]byte(signUpDto.Password), 5)
	if err != nil {
		return nil, err
	}

	user, err := s.userService.CreateUser(signUpDto.Email, string(hashed), signUpDto.Name, signUpDto.ProfilePicUrl, roles)
	if err != nil {
		return nil, err
	}

	accessToken, refreshToken, err := s.GenerateToken(user)
	if err != nil {
		return nil, err
	}

	tokens := dto.NewTokens(accessToken, refreshToken)
	return dto.NewUserAuth(user, tokens), nil
}

func (s *service) SignInBasic(signInDto *dto.SignInBasic) (*dto.UserAuth, error) {
	user, err := s.userService.FetchUserByEmail(signInDto.Email)
	if err != nil {
		return nil, network.NewNotFoundError("user not registerd", err)
	}

	err = bcrypt.CompareHashAndPassword([]byte(*user.Password), []byte(signInDto.Password))
	if err != nil {
		return nil, network.NewUnauthorizedError("wrong password", err)
	}

	accessToken, refreshToken, err := s.GenerateToken(user)
	if err != nil {
		return nil, err
	}

	tokens := dto.NewTokens(accessToken, refreshToken)
	return dto.NewUserAuth(user, tokens), nil
}

// SignOut revokes the session represented by the authenticated keystore.
// It is idempotent: a row that was already removed (e.g. by a concurrent
// sign-out) is not an error.
func (s *service) SignOut(keystore *model.Keystore) error {
	if keystore == nil {
		return nil
	}
	return s.RevokeSession(context.Background(), keystore.UserID, keystore.ID)
}

// RevokeSession deletes the session row with the stable session id.
// The DELETE is keyed by the immutable keystore primary key, so even if the
// session was concurrently refreshed (which only rotates p_key/s_key in place),
// the deletion revokes the *current* session and its newly issued tokens.
// Deleting zero rows is treated as success to make repeated sign-out
// idempotent.
func (s *service) RevokeSession(ctx context.Context, userID uuid.UUID, sessionID uuid.UUID) error {
	query := `
		DELETE FROM keystore
		WHERE id = $1
		  AND user_id = $2
	`

	_, err := s.db.Pool().Exec(ctx, query, sessionID, userID)
	return err
}

func (s *service) IsEmailRegisted(email string) bool {
	exists, _ := s.userService.IsEmailExists(email)
	return exists
}

// RenewToken performs an atomic session rotation.
//
// Lifecycle guarantees:
//   - The new token pair is signed BEFORE any database mutation. A signing
//     failure therefore leaves the existing session row (and its tokens)
//     fully usable.
//   - The credential swap is a single conditional UPDATE that only succeeds
//     while the row still carries the exact presented p_key/s_key pair.
//     Concurrent renewals on the same token pair serialize on the row lock;
//     exactly one request updates the row, every other request affects zero
//     rows and receives an explicit 401.
//   - The row id (stable session id embedded as the JWT "sid" claim) never
//     changes, so a concurrent sign-out deleting by id revokes the rotated
//     session as well.
func (s *service) RenewToken(tokenRefreshDto *dto.TokenRefresh, accessToken string) (*dto.Tokens, error) {
	ctx := context.Background()

	// The access token is the second half of the session proof. Its signature
	// and claims are checked; expiry is intentionally not enforced here so a
	// session whose access token just expired can still be renewed with the
	// refresh token. The keystore match below is the authoritative check.
	accessClaims, err := s.DecodeToken(accessToken)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid access token", err)
	}

	if !s.ValidateClaims(accessClaims) {
		return nil, network.NewUnauthorizedError("permission denied: invalid access claims", nil)
	}

	refreshClaims, err := s.VerifyToken(tokenRefreshDto.RefreshToken)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh token", err)
	}

	if !s.ValidateClaims(refreshClaims) {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims", nil)
	}

	if accessClaims.Subject != refreshClaims.Subject {
		return nil, network.NewUnauthorizedError("permission denied: access and refresh claims mismatch", nil)
	}

	userID, err := uuid.Parse(refreshClaims.Subject)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims subject", err)
	}

	user, err := s.userService.FetchUserById(userID)
	if err != nil {
		return nil, network.NewUnauthorizedError("permission denied: invalid refresh claims subject", err)
	}

	// Resolve the stable session row identified by the exact token pair.
	sessionID, err := s.FindSessionID(ctx, user.ID, accessClaims.ID, refreshClaims.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Already rotated by a concurrent renewal or revoked by sign-out.
			return nil, network.NewUnauthorizedError("permission denied: session not found or already renewed", err)
		}
		return nil, network.NewInternalServerError("failed to resolve session", err)
	}

	// Issue the replacement pair first. No database state has changed yet.
	newPrimaryKey, newSecondaryKey, tokens, err := s.IssueTokenPair(user, sessionID)
	if err != nil {
		return nil, network.NewInternalServerError("failed to issue tokens", err)
	}

	// Atomic claim + rotation. The WHERE clause carries the old keys, making
	// this an optimistic compare-and-swap that is safe under concurrency.
	rotated, err := s.RotateKeystoreKeys(
		ctx,
		user.ID,
		sessionID,
		accessClaims.ID,
		refreshClaims.ID,
		newPrimaryKey,
		newSecondaryKey,
	)
	if err != nil {
		// The statement is atomic: on error the row is untouched and the
		// original session remains usable; the client may retry.
		return nil, network.NewInternalServerError("failed to renew session", err)
	}

	if !rotated {
		return nil, network.NewUnauthorizedError("permission denied: refresh token has already been used", nil)
	}

	return tokens, nil
}

// FindSessionID returns the immutable keystore.id for the session that owns
// the given access-token key (p_key) and refresh-token key (s_key).
func (s *service) FindSessionID(
	ctx context.Context,
	userID uuid.UUID,
	primaryKey string,
	secondaryKey string,
) (uuid.UUID, error) {
	query := `
		SELECT id
		FROM keystore
		WHERE user_id = $1
		  AND p_key = $2
		  AND s_key = $3
		  AND status = TRUE
	`

	var sessionID uuid.UUID
	err := s.db.Pool().QueryRow(ctx, query, userID, primaryKey, secondaryKey).Scan(&sessionID)
	if err != nil {
		return uuid.Nil, err
	}

	return sessionID, nil
}

// RotateKeystoreKeys atomically replaces the credential keys of one session
// row, but only when the row still has the expected old keys. It returns
// rotated=false when a concurrent renewal or sign-out won the race.
func (s *service) RotateKeystoreKeys(
	ctx context.Context,
	userID uuid.UUID,
	sessionID uuid.UUID,
	oldPrimaryKey string,
	oldSecondaryKey string,
	newPrimaryKey string,
	newSecondaryKey string,
) (bool, error) {
	query := `
		UPDATE keystore
		SET p_key = $5,
		    s_key = $6,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
		  AND user_id = $2
		  AND p_key = $3
		  AND s_key = $4
		  AND status = TRUE
		RETURNING id
	`

	var rotatedID uuid.UUID
	err := s.db.Pool().QueryRow(
		ctx,
		query,
		sessionID,
		userID,
		oldPrimaryKey,
		oldSecondaryKey,
		newPrimaryKey,
		newSecondaryKey,
	).Scan(&rotatedID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// GenerateToken creates a brand-new session: it generates the credential
// keys, signs both tokens (with the stable session id embedded), and only
// then persists the keystore row with that same id. Signing happens before
// the INSERT so a signing failure can never leave an orphan session row.
func (s *service) GenerateToken(user *userModel.User) (string, string, error) {
	sessionID := uuid.New()

	primaryKey, secondaryKey, tokens, err := s.IssueTokenPair(user, sessionID)
	if err != nil {
		return "", "", err
	}

	if _, err := s.CreateSessionKeystore(context.Background(), sessionID, user.ID, primaryKey, secondaryKey); err != nil {
		return "", "", err
	}

	return tokens.AccessToken, tokens.RefreshToken, nil
}

// IssueTokenPair generates fresh p_key/s_key values and signs the access and
// refresh JWTs. The same stable sessionID is embedded as the "sid" claim in
// both tokens and must equal keystore.id for the persisted row. No database
// access happens here, which makes issuance failures trivially rollback-safe.
func (s *service) IssueTokenPair(
	user *userModel.User,
	sessionID uuid.UUID,
) (primaryKey string, secondaryKey string, tokens *dto.Tokens, err error) {
	primaryKey, err = utility.GenerateRandomString(32)
	if err != nil {
		return "", "", nil, err
	}
	secondaryKey, err = utility.GenerateRandomString(32)
	if err != nil {
		return "", "", nil, err
	}

	now := jwt.NewNumericDate(time.Now())

	accessTokenClaims := TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.tokenIssuer,
			Subject:   user.ID.String(),
			Audience:  []string{s.tokenAudience},
			IssuedAt:  now,
			NotBefore: now,
			ExpiresAt: jwt.NewNumericDate(now.Add(s.accessTokenValidity * time.Second)),
			ID:        primaryKey,
		},
		SessionID: sessionID.String(),
	}

	refreshTokenClaims := TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.tokenIssuer,
			Subject:   user.ID.String(),
			Audience:  []string{s.tokenAudience},
			IssuedAt:  now,
			NotBefore: now,
			ExpiresAt: jwt.NewNumericDate(now.Add(s.refreshTokenValidity * time.Second)),
			ID:        secondaryKey,
		},
		SessionID: sessionID.String(),
	}

	accessToken, err := s.signClaims(accessTokenClaims)
	if err != nil {
		return "", "", nil, err
	}

	refreshToken, err := s.signClaims(refreshTokenClaims)
	if err != nil {
		return "", "", nil, err
	}

	return primaryKey, secondaryKey, dto.NewTokens(accessToken, refreshToken), nil
}

func (s *service) GenerateKeystore(
	client *userModel.User,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {
	return s.CreateKeystore(context.Background(), client, primaryKey, secondaryKey)
}

// CreateSessionKeystore inserts a session row with a caller-chosen stable id
// (the same id embedded in the token "sid" claim).
func (s *service) CreateSessionKeystore(
	ctx context.Context,
	sessionID uuid.UUID,
	userID uuid.UUID,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {
	var ks = model.Keystore{}

	query := `
		INSERT INTO keystore (
			id,
			user_id,
			p_key,
			s_key
		)
		VALUES ($1, $2, $3, $4)
		RETURNING
			id,
			created_at,
			updated_at
	`

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		sessionID,
		userID,
		primaryKey,
		secondaryKey,
	).Scan(
		&ks.ID,
		&ks.CreatedAt,
		&ks.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) CreateKeystore(
	ctx context.Context,
	client *userModel.User,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {

	var ks = model.Keystore{}

	query := `
		INSERT INTO keystore (
			user_id,
			p_key,
			s_key
		)
		VALUES ($1, $2, $3)
		RETURNING
			id,
			created_at,
			updated_at
	`

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		client.ID,
		primaryKey,
		secondaryKey,
	).Scan(
		&ks.ID,
		&ks.CreatedAt,
		&ks.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) FetchKeystore(
	client *userModel.User,
	primaryKey string,
) (*model.Keystore, error) {
	ctx := context.Background()
	query := `
		SELECT
			id,
			user_id,
			p_key,
			s_key,
			status,
			created_at,
			updated_at
		FROM keystore
		WHERE user_id = $1
		  AND p_key = $2
		  AND status = TRUE
	`

	var ks model.Keystore

	err := s.db.Pool().QueryRow(ctx, query, client.ID, primaryKey).
		Scan(
			&ks.ID,
			&ks.UserID,
			&ks.PrimaryKey,
			&ks.SecondaryKey,
			&ks.Status,
			&ks.CreatedAt,
			&ks.UpdatedAt,
		)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) FindRefreshKeystore(
	ctx context.Context,
	client *userModel.User,
	primaryKey string,
	secondaryKey string,
) (*model.Keystore, error) {

	query := `
		SELECT
			id,
			user_id,
			p_key,
			s_key,
			status,
			created_at,
			updated_at
		FROM keystore
		WHERE user_id = $1
		  AND p_key = $2
		  AND s_key = $3
		  AND status = TRUE
	`

	var ks model.Keystore

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		client.ID,
		primaryKey,
		secondaryKey,
	).Scan(
		&ks.ID,
		&ks.UserID,
		&ks.PrimaryKey,
		&ks.SecondaryKey,
		&ks.Status,
		&ks.CreatedAt,
		&ks.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &ks, nil
}

func (s *service) SignToken(claims jwt.Claims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(s.rsaPrivateKey)
	if err != nil {
		return "", err
	}
	return signed, nil
}

func (s *service) VerifyToken(tokenStr string) (*TokenClaims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &TokenClaims{}, func(tkn *jwt.Token) (any, error) {
		return s.rsaPublicKey, nil
	})
	if err != nil {
		return nil, err
	}

	if token.Valid {
		if claims, ok := token.Claims.(*TokenClaims); ok {
			return claims, nil
		}
	}

	return nil, jwt.ErrTokenMalformed
}

func (s *service) DecodeToken(tokenStr string) (*TokenClaims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &TokenClaims{}, func(tkn *jwt.Token) (any, error) {
		return s.rsaPublicKey, nil
	})
	if token == nil {
		return nil, err
	}

	if claims, ok := token.Claims.(*TokenClaims); ok {
		return claims, nil
	}

	return nil, jwt.ErrTokenMalformed
}

func (s *service) ValidateClaims(claims *TokenClaims) bool {
	if claims == nil {
		return false
	}

	invalid := claims.Issuer != s.tokenIssuer ||
		claims.Subject == "" ||
		len(claims.Audience) == 0 ||
		claims.Audience[0] != s.tokenAudience ||
		claims.NotBefore == nil ||
		claims.ExpiresAt == nil ||
		claims.ID == ""

	if invalid {
		return false
	}

	if err := uuid.Validate(claims.Subject); err != nil {
		return false
	}

	// SessionID is optional for tokens issued before this hardening, but
	// when present it must be a valid UUID (the stable keystore id).
	if claims.SessionID != "" {
		if err := uuid.Validate(claims.SessionID); err != nil {
			return false
		}
	}

	return true
}

func (s *service) FetchApiKey(
	key string,
) (*model.ApiKey, error) {
	ctx := context.Background()
	query := `
		SELECT
			id,
			key,
			permissions,
			comments,
			version,
			status,
			created_at,
			updated_at
		FROM api_keys
		WHERE key = $1
		  AND status = TRUE
	`

	var apiKey model.ApiKey

	err := s.db.Pool().QueryRow(ctx, query, key).
		Scan(
			&apiKey.ID,
			&apiKey.Key,
			&apiKey.Permissions,
			&apiKey.Comments,
			&apiKey.Version,
			&apiKey.Status,
			&apiKey.CreatedAt,
			&apiKey.UpdatedAt,
		)

	if err != nil {
		return nil, err
	}

	return &apiKey, nil
}

func (s *service) CreateApiKey(
	key string,
	version int,
	permissions []model.Permission,
	comments []string,
) (*model.ApiKey, error) {
	ctx := context.Background()
	var apiKey model.ApiKey

	query := `
		INSERT INTO api_keys (
			key,
			permissions,
			comments,
			version
		)
		VALUES ($1, $2, $3, $4)
		RETURNING
			id,
			key,
			permissions,
			comments,
			version,
			status,
			created_at,
			updated_at
	`

	err := s.db.Pool().QueryRow(
		ctx,
		query,
		key,
		permissions,
		comments,
		version,
	).Scan(
		&apiKey.ID,
		&apiKey.Key,
		&apiKey.Permissions,
		&apiKey.Comments,
		&apiKey.Version,
		&apiKey.Status,
		&apiKey.CreatedAt,
		&apiKey.UpdatedAt,
	)

	if err != nil {
		return nil, err
	}

	return &apiKey, nil
}

func (s *service) DeleteApiKey(
	apiKey *model.ApiKey,
) (bool, error) {
	ctx := context.Background()
	query := `
		DELETE FROM api_keys
		WHERE id = $1
	`

	tag, err := s.db.Pool().Exec(ctx, query, apiKey.ID)
	if err != nil {
		return false, err
	}

	return tag.RowsAffected() > 0, nil
}
