// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package authentication

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	authenticationv1alpha1 "github.com/gardener/oidc-webhook-authenticator/apis/authentication/v1alpha1"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	"github.com/gardener/oidc-webhook-authenticator/webhook/metrics"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	ctrl "sigs.k8s.io/controller-runtime"
)

// RegistryVersionExtraKey is the extra key under which the version of the
// authenticator registry that served a successful token validation is exposed.
const RegistryVersionExtraKey = "gardener.cloud/authenticator/registry-version"

// errShuttingDown is returned when a rebuild result cannot be committed because
// the process has started shutting down.
var errShuttingDown = errors.New("the authenticator is shutting down and no longer accepts registry changes")

// authenticatorRegistry is an immutable snapshot of the complete set of
// authenticators. Instances are never modified after publication; a rebuild
// always produces a brand-new snapshot that replaces the previous one in a
// single atomic operation.
type authenticatorRegistry struct {
	// version is a strictly increasing identifier of the snapshot, starting at 1
	// for the first successfully published content.
	version int64
	// issuerHandlers maps an issuer URL to the authenticators handling that
	// issuer in a fixed attempt order (sorted by OpenIDConnect resource name).
	issuerHandlers map[string][]*authenticatorInfo
}

// unionAuthTokenHandler authenticates tokens using a chain of authenticator.Token objects.
//
// The currently effective registry is held behind an atomic pointer so that
// token validations always observe one complete, consistent snapshot while
// rebuilds construct a replacement snapshot without touching the serving state.
type unionAuthTokenHandler struct {
	// rebuildMu serializes registry commits and shutdown transitions. It is held
	// only for the short commit phase, never while a registry is being built.
	rebuildMu sync.Mutex
	registry  atomic.Pointer[authenticatorRegistry]
	// gate, when closed/shutting-down, prevents any further rebuild result from
	// being committed after the process started shutting down.
	gate *lifecycle.Gate
	log  logr.Logger
}

func newUnionAuthTokenHandler(gate *lifecycle.Gate) *unionAuthTokenHandler {
	handler := &unionAuthTokenHandler{
		gate: gate,
		log:  ctrl.Log.WithName("unionAuthTokenHandler"),
	}
	handler.registry.Store(&authenticatorRegistry{
		version:        0,
		issuerHandlers: map[string][]*authenticatorInfo{},
	})
	return handler
}

// AuthenticateToken authenticates the token using a chain of authenticator.Token objects.
//
// The whole request is served from a single immutable registry snapshot, so the
// reported registry version, authenticator name and uid always belong to the
// same effective content even if a rebuild happens concurrently.
func (u *unionAuthTokenHandler) AuthenticateToken(ctx context.Context, token string) (*authenticator.Response, bool, error) {
	iss, err := getIssuerURL(token)
	if err != nil {
		u.log.V(10).Info("Failed retrieving issuer URL from token", "error", err)
		return nil, false, err
	}

	registry := u.registry.Load()
	handlers, ok := registry.issuerHandlers[iss]
	if !ok {
		u.log.V(10).Info(fmt.Sprintf("No available handlers for issuer %s", iss))
		return nil, false, nil
	}

	for _, h := range handlers {
		fulfilled, err := areExpirationRequirementsFulfilled(token, h.maxTokenValiditySeconds)
		if err != nil {
			// keep iterating over the handlers
			// since the requirements can be met for a different handler
			u.log.V(10).Info("Token expiration requirements are not fulfilled", "error", err)
			continue
		}
		if !fulfilled {
			// keep iterating over the handlers
			// since the requirements can be met for a different handler
			u.log.V(10).Info("Token expiration requirements are not fulfilled")
			continue
		}

		resp, authenticated, err := h.AuthenticateToken(ctx, token)

		if !authenticated && err != nil {
			u.log.V(10).Info("Authentication error", "error", err)
		}

		if err == nil && authenticated {
			userName := resp.User.GetName()
			// Mark token as invalid when userName has "system:" prefix.
			if strings.HasPrefix(userName, authenticationv1alpha1.SystemPrefix) {
				// TODO add logging

				return nil, false, nil
			}

			filteredGroups := []string{}
			for _, group := range resp.User.GetGroups() {
				// ignore groups with "system:" prefix
				if !strings.HasPrefix(group, authenticationv1alpha1.SystemPrefix) {
					filteredGroups = append(filteredGroups, group)
				}
			}

			extra := map[string][]string{
				"gardener.cloud/authenticator/name": {h.name},
				"gardener.cloud/authenticator/uid":  {string(h.uid)},
				RegistryVersionExtraKey:             {strconv.FormatInt(registry.version, 10)},
			}

			extraClaims, err := extractClaims(token, h.extraClaims)
			if err != nil {
				u.log.V(10).Info("Loading extra claims failed", "error", err)
				continue
			}

			for key, val := range extraClaims {
				extra["gardener.cloud/user/"+strings.ToLower(key)] = val
			}

			info := &authenticator.Response{
				User: &user.DefaultInfo{
					Name:   userName,
					Extra:  extra,
					Groups: filteredGroups,
					UID:    resp.User.GetUID(),
				},
			}

			return info, true, nil
		}
	}

	return nil, false, nil
}

// commit publishes a fully rebuilt registry in a single atomic step. The new
// snapshot receives a version that is exactly one greater than the currently
// effective one, so versions are monotonically increasing and never repeated
// even when rebuilds fail or run concurrently.
//
// After shutdown has started, commit refuses to publish anything and returns
// errShuttingDown; the previous registry then stays effective for the remainder
// of the process lifetime.
func (u *unionAuthTokenHandler) commit(issuerHandlers map[string][]*authenticatorInfo) error {
	u.rebuildMu.Lock()
	defer u.rebuildMu.Unlock()

	if u.gate != nil && u.gate.ShuttingDown() {
		return errShuttingDown
	}

	current := u.registry.Load()
	next := &authenticatorRegistry{
		version:        current.version + 1,
		issuerHandlers: issuerHandlers,
	}
	u.registry.Store(next)
	metrics.SetAuthenticatorRegistryVersion(next.version)

	u.log.Info("Published rebuilt authenticator registry", "version", next.version, "issuers", len(issuerHandlers))
	return nil
}

// markShuttingDown flips the shutdown gate while holding the rebuild lock, so a
// rebuild that already passed the gate check can still finish its commit but no
// new rebuild result can be committed afterwards.
func (u *unionAuthTokenHandler) markShuttingDown() {
	u.rebuildMu.Lock()
	defer u.rebuildMu.Unlock()
	if u.gate != nil {
		u.gate.MarkShuttingDown()
	}
}

// MarkShuttingDown signals that the process is shutting down. After this call,
// rebuild results can no longer be committed to the registry and new token
// validation requests are rejected by the serving layer. It is safe to call
// multiple times.
func (r *OpenIDConnectReconciler) MarkShuttingDown() {
	if r.unionAuthTokenHandler != nil {
		r.unionAuthTokenHandler.markShuttingDown()
		return
	}
	if r.Gate != nil {
		r.Gate.MarkShuttingDown()
	}
}

// RegistryVersion returns the version of the currently effective registry.
// It is primarily intended for read-only verification in tests; the same value
// is exposed through the /metrics endpoint.
func (u *unionAuthTokenHandler) RegistryVersion() int64 {
	return u.registry.Load().version
}

type authenticatorInfo struct {
	authenticator.Token
	name                    string
	uid                     types.UID
	maxTokenValiditySeconds *int64
	extraClaims             []string
}
