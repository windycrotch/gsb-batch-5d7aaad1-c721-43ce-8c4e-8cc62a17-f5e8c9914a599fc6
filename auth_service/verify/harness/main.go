// Command verify-server boots the real auth-service HTTP stack (real gin
// routes, real auth/user services, real PostgreSQL) without requiring
// Redis or NATS. It exists solely to provide a reproducible HTTP entry point
// for the session-lifecycle verification scenarios under verify/.
//
// Configuration is via environment variables (all have defaults matching the
// local dockerized verification database):
//
//	AUTH_VERIFY_ADDR          listen address            (default 127.0.0.1:18080)
//	AUTH_PG_HOST              PostgreSQL host           (default 127.0.0.1)
//	AUTH_PG_PORT              PostgreSQL port           (default 55440)
//	AUTH_PG_USER              PostgreSQL user           (default auth_app)
//	AUTH_PG_PASSWORD          PostgreSQL password       (default changeit)
//	AUTH_PG_NAME              PostgreSQL database       (default auth_db)
//	AUTH_KEY_DIR              directory with private.pem/public.pem (default ../../keys)
//	AUTH_TOKEN_ISSUER         JWT issuer                (default api.goserve.afteracademy.com)
//	AUTH_TOKEN_AUDIENCE       JWT audience              (default goserve.afteracademy.com)
//	AUTH_ACCESS_TTL_SEC       access token TTL seconds  (default 7200)
//	AUTH_REFRESH_TTL_SEC      refresh token TTL seconds (default 604800)
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/afteracademy/gomicro/auth-service/api/auth"
	authMW "github.com/afteracademy/gomicro/auth-service/api/auth/middleware"
	"github.com/afteracademy/gomicro/auth-service/api/user"
	"github.com/afteracademy/gomicro/auth-service/config"
	coreMW "github.com/afteracademy/goserve/v2/middleware"
	"github.com/afteracademy/goserve/v2/network"
	"github.com/afteracademy/goserve/v2/postgres"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"
)

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envUint64(key string, fallback uint64) uint64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func main() {
	gin.SetMode(gin.ReleaseMode)

	keyDir := env("AUTH_KEY_DIR", "../../keys")
	envCfg := &config.Env{
		GoMode:                  "release",
		ServerHost:              "127.0.0.1",
		ServerPort:              18080,
		DBHost:                  env("AUTH_PG_HOST", "127.0.0.1"),
		DBPort:                  uint16(envUint64("AUTH_PG_PORT", 55440)),
		DBName:                  env("AUTH_PG_NAME", "auth_db"),
		DBUser:                  env("AUTH_PG_USER", "auth_app"),
		DBUserPwd:               env("AUTH_PG_PASSWORD", "changeit"),
		DBMinPoolSize:           1,
		DBMaxPoolSize:           16,
		DBQueryTimeout:          30,
		RSAPrivateKeyPath:       filepath.Join(keyDir, "private.pem"),
		RSAPublicKeyPath:        filepath.Join(keyDir, "public.pem"),
		AccessTokenValiditySec:  envUint64("AUTH_ACCESS_TTL_SEC", 7200),
		RefreshTokenValiditySec: envUint64("AUTH_REFRESH_TTL_SEC", 604800),
		TokenIssuer:             env("AUTH_TOKEN_ISSUER", "api.goserve.afteracademy.com"),
		TokenAudience:           env("AUTH_TOKEN_AUDIENCE", "goserve.afteracademy.com"),
	}

	db := postgres.NewDatabase(context.Background(), postgres.DbConfig{
		User:        envCfg.DBUser,
		Pwd:         envCfg.DBUserPwd,
		Host:        envCfg.DBHost,
		Port:        envCfg.DBPort,
		Name:        envCfg.DBName,
		MinPoolSize: envCfg.DBMinPoolSize,
		MaxPoolSize: envCfg.DBMaxPoolSize,
		Timeout:     time.Duration(envCfg.DBQueryTimeout) * time.Second,
	})
	db.Connect()
	defer db.Disconnect()

	userService := user.NewService(db)
	authService := auth.NewService(db, envCfg, userService)

	authProvider := authMW.NewAuthenticationProvider(authService, userService)
	authzProvider := authMW.NewAuthorizationProvider(authService)

	engine := gin.New()
	coreMW.NewErrorCatcher().Attach(engine)
	if v, ok := binding.Validator.Engine().(*validator.Validate); ok {
		v.RegisterTagNameFunc(network.CustomTagNameFunc())
	}

	// Mount exactly like goserve's network router does: each controller is
	// mounted under its declared base path (auth is "/", user is "/profile").
	auth.NewController(authProvider, authzProvider, authService, userService).
		MountRoutes(engine.Group("/"))
	user.NewController(authProvider, authzProvider, userService).
		MountRoutes(engine.Group("/profile"))

	engine.GET("/healthz", func(ctx *gin.Context) {
		ctx.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	addr := env("AUTH_VERIFY_ADDR", "127.0.0.1:18080")
	log.Printf("verify-server listening on http://%s (db=%s:%d/%s)", addr, envCfg.DBHost, envCfg.DBPort, envCfg.DBName)

	server := &http.Server{Addr: addr, Handler: engine}
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}
