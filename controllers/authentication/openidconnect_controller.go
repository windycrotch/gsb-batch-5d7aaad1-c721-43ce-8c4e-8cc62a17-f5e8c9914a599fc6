// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package authentication

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	authenticationv1alpha1 "github.com/gardener/oidc-webhook-authenticator/apis/authentication/v1alpha1"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-logr/logr"
	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/apiserver/plugin/pkg/authenticator/token/oidc"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// OpenIDConnectReconciler reconciles an OpenIDConnect object
type OpenIDConnectReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	// Gate is shared with the serving layer: once it marks shutdown, no further
	// rebuild result is committed to the registry.
	Gate *lifecycle.Gate
	*unionAuthTokenHandler
	ResyncPeriod time.Duration
}

// +kubebuilder:rbac:groups=authentication.gardener.cloud,resources=openidconnects,verbs=get;list;watch

// Reconcile reconciles OIDC objects.
//
// Every reconciliation rebuilds the complete authenticator registry from
// scratch: the desired state of all OpenIDConnect resources is read and every
// authenticator is constructed before any of them is published. Only when the
// whole rebuild succeeds is the previous registry replaced atomically in a
// single commit. A failed rebuild leaves the previously effective registry
// untouched, so token validation keeps working against the last known good
// content. Resources that were deleted or whose issuer changed cannot leave
// stale entries behind because they are simply absent from the freshly
// computed registry.
func (r *OpenIDConnectReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithName("rebuild")

	log.Info("Rebuilding authenticator registry")
	defer log.Info("Registry rebuild finished")

	configList := &authenticationv1alpha1.OpenIDConnectList{}
	if err := r.List(ctx, configList); err != nil {
		// Listing is a read of the cache/API server; nothing has been touched yet.
		return reconcile.Result{}, err
	}

	// Build the complete new registry locally. The currently effective registry
	// is not modified until the whole build has succeeded.
	next, err := r.buildRegistry(ctx, log, configList.Items)
	if err != nil {
		log.Error(err, "Registry rebuild failed, keeping the previously effective registry")
		// Requeue so that transient failures (e.g. unreachable identity provider)
		// are retried while the old registry keeps serving.
		return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if err := r.commit(next); err != nil {
		// The only expected error is a shutdown that started while the rebuild
		// was in flight; do not requeue in that case.
		log.Info("Registry rebuild result was not published", "error", err.Error())
		return reconcile.Result{}, nil
	}

	return ctrl.Result{RequeueAfter: r.ResyncPeriod}, nil
}

// buildRegistry constructs the complete new registry from the given resources.
// It performs no writes to the effective registry: on any error the caller can
// simply discard the returned map and keep serving the previous snapshot.
func (r *OpenIDConnectReconciler) buildRegistry(ctx context.Context, log logr.Logger, configs []authenticationv1alpha1.OpenIDConnect) (map[string][]*authenticatorInfo, error) {
	next := map[string][]*authenticatorInfo{}

	// Deterministic processing order gives deterministic failure behavior and
	// keeps the attempt order of providers stable across rebuilds.
	sort.Slice(configs, func(i, j int) bool {
		return configs[i].Name < configs[j].Name
	})

	for i := range configs {
		config := &configs[i]

		if config.DeletionTimestamp != nil {
			// A resource that is being deleted must not end up in the new
			// registry; skipping it removes every trace of it on commit.
			log.Info("Skipping OpenIDConnect resource with deletion timestamp", "openidconnect", config.Name)
			continue
		}

		info, err := r.buildAuthenticatorInfo(ctx, log, config)
		if err != nil {
			return nil, fmt.Errorf("building authenticator for OpenIDConnect %q failed: %w", config.Name, err)
		}

		next[config.Spec.IssuerURL] = append(next[config.Spec.IssuerURL], info)
	}

	// Sort the authenticators of each issuer by name so that the attempt order
	// for tokens of that issuer is stable between requests and rebuilds.
	for issuer := range next {
		sort.Slice(next[issuer], func(i, j int) bool {
			return next[issuer][i].name < next[issuer][j].name
		})
	}

	return next, nil
}

// buildAuthenticatorInfo constructs a single authenticator from one
// OpenIDConnect resource without mutating any shared state.
func (r *OpenIDConnectReconciler) buildAuthenticatorInfo(ctx context.Context, log logr.Logger, config *authenticationv1alpha1.OpenIDConnect) (*authenticatorInfo, error) {
	algs := make([]string, 0, len(config.Spec.SupportedSigningAlgs))

	for _, alg := range config.Spec.SupportedSigningAlgs {
		algs = append(algs, string(alg))
	}

	var (
		caBundle dynamiccertificates.CAContentProvider
		keySet   gooidc.KeySet
		err      error
	)
	if config.Spec.CABundle != nil {
		caBundle, err = dynamiccertificates.NewStaticCAContent("CABundle", config.Spec.CABundle)
		if err != nil {
			return nil, fmt.Errorf("invalid CABundle: %w", err)
		}
	}

	if len(config.Spec.JWKS.Keys) != 0 {
		keySet, err = newStaticKeySet(config.Spec.JWKS.Keys, algs)
		if err != nil {
			return nil, fmt.Errorf("invalid static JWKS KeySet: %w", err)
		}
	} else {
		// retrieve the JWKS keySet from the jwksURL endpoint
		keySet, err = remoteKeySet(ctx, log, config.Spec.IssuerURL, config.Spec.CABundle)
		if err != nil {
			return nil, fmt.Errorf("invalid remote JWKS KeySet: %w", err)
		}
	}

	var (
		groupsPrefix   string
		usernamePrefix string
	)

	if config.Spec.GroupsPrefix != nil && len(*config.Spec.GroupsPrefix) > 0 {
		if *config.Spec.GroupsPrefix != authenticationv1alpha1.ClaimPrefixingDisabled {
			groupsPrefix = *config.Spec.GroupsPrefix
		}
	} else {
		groupsPrefix = config.Name + "/"
	}
	if config.Spec.UsernamePrefix != nil && len(*config.Spec.UsernamePrefix) > 0 {
		if *config.Spec.UsernamePrefix != authenticationv1alpha1.ClaimPrefixingDisabled {
			usernamePrefix = *config.Spec.UsernamePrefix
		}
	} else {
		usernamePrefix = config.Name + "/"
	}

	// If audiences are not set, use the client ID as the audience.
	// TODO(theoddora): remove this logic in a future release when ClientID field is removed and already existing OIDCs have migrated to use Audienece.
	audiences := config.Spec.Audiences
	if len(audiences) == 0 {
		if config.Spec.ClientID != "" {
			audiences = []string{config.Spec.ClientID}
		} else {
			return nil, fmt.Errorf("OIDC config %s must specify at least one audience or a clientID", config.Name)
		}
	}

	jwtAuthenticator := apiserver.JWTAuthenticator{
		Issuer: apiserver.Issuer{
			// TODO(theoddora): Make the Audiences field required in a future release when ClientID is removed.
			AudienceMatchPolicy: apiserver.AudienceMatchPolicyMatchAny,
			Audiences:           audiences,
			URL:                 config.Spec.IssuerURL,
		},
	}

	if config.Spec.UsernameClaim != nil {
		jwtAuthenticator.ClaimMappings.Username = apiserver.PrefixedClaimOrExpression{
			Prefix: &usernamePrefix,
			Claim:  *config.Spec.UsernameClaim,
		}
	}

	if config.Spec.GroupsClaim != nil {
		jwtAuthenticator.ClaimMappings.Groups = apiserver.PrefixedClaimOrExpression{
			Prefix: &groupsPrefix,
			Claim:  *config.Spec.GroupsClaim,
		}
	}

	if len(config.Spec.RequiredClaims) > 0 {
		claimValidationRules := make([]apiserver.ClaimValidationRule, 0, len(config.Spec.RequiredClaims))
		for claim, value := range config.Spec.RequiredClaims {
			claimValidationRules = append(claimValidationRules, apiserver.ClaimValidationRule{
				Claim:         claim,
				RequiredValue: value,
			})
		}
		jwtAuthenticator.ClaimValidationRules = claimValidationRules
	}

	opts := oidc.Options{
		JWTAuthenticator:     jwtAuthenticator,
		KeySet:               keySet,
		SupportedSigningAlgs: algs,
		CAContentProvider:    caBundle,
	}

	auth, err := oidc.New(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("invalid OIDC authenticator: %w", err)
	}

	return &authenticatorInfo{
		Token:                   auth,
		name:                    config.Name,
		uid:                     config.UID,
		maxTokenValiditySeconds: config.Spec.MaxTokenExpirationSeconds,
		extraClaims:             config.Spec.ExtraClaims,
	}, nil
}

// SetupWithManager specifies how the controller is built to watch custom resources of kind OpenIDConnect
func (r *OpenIDConnectReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.unionAuthTokenHandler == nil {
		r.unionAuthTokenHandler = newUnionAuthTokenHandler(r.Gate)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&authenticationv1alpha1.OpenIDConnect{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 50,
			RateLimiter: workqueue.NewTypedMaxOfRateLimiter(
				workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Second, time.Minute),
				&workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
			),
		}).
		WithEventFilter(predicate.GenerationChangedPredicate{}).
		Complete(r)
}

type providerJSON struct {
	Issuer      string   `json:"issuer"`
	AuthURL     string   `json:"authorization_endpoint"`
	TokenURL    string   `json:"token_endpoint"`
	JWKSURL     string   `json:"jwks_uri"`
	UserInfoURL string   `json:"userinfo_endpoint"`
	Algorithms  []string `json:"id_token_signing_alg_values_supported"`
}

// staticKeySet implements gooidc.KeySet.
type staticKeySet struct {
	keys                []jose.JSONWebKey
	signatureAlgorithms []jose.SignatureAlgorithm
}

// VerifySignature validates the signature of the JWT using static JWKs and returns the payload.
func (s staticKeySet) VerifySignature(_ context.Context, jwt string) (payload []byte, err error) {
	jws, err := jose.ParseSigned(jwt, s.signatureAlgorithms)
	if err != nil {
		return nil, err
	}
	if len(jws.Signatures) == 0 {
		return nil, fmt.Errorf("jwt contained no signatures")
	}
	kid := jws.Signatures[0].Header.KeyID

	// The "kid" header is optional, see https://www.rfc-editor.org/rfc/rfc7515#section-4.1.4.
	// If it is not set, try all keys, the same way the remote key set does.
	for _, key := range s.keys {
		if kid == "" || key.KeyID == kid {
			if payload, err = jws.Verify(key); err == nil {
				return payload, nil
			}
		}
	}
	if err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("no keys matches jwk keyid")
}

// remoteKeySet uses HTTP GET to discover the JWKs URL of the issuer
// and returns a KeySet that can validate JSON web tokens by fetching
// JSON web token sets hosted at that remote URL.
func remoteKeySet(ctx context.Context, log logr.Logger, issuer string, cabundle []byte) (gooidc.KeySet, error) {
	wellKnown := strings.TrimSuffix(issuer, "/") + "/.well-known/openid-configuration"

	var caCertPool *x509.CertPool
	if cabundle != nil {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(cabundle)
		caCertPool = pool
	} else {
		pool, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		caCertPool = pool
	}

	tr := net.SetTransportDefaults(&http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    caCertPool,
			MinVersion: tls.VersionTLS12,
		},
	})

	httpClient := &http.Client{Transport: tr, Timeout: 15 * time.Second}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, err
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Error(err, "failed closing response body")
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("unable to read response body: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", resp.Status, body)
	}

	var p providerJSON
	err = unmarshalResp(resp, body, &p)
	if err != nil {
		return nil, fmt.Errorf("oidc: failed to decode provider discovery object: %v", err)
	}

	if p.Issuer != issuer {
		return nil, fmt.Errorf("oidc: issuer did not match the issuer returned by provider, expected %q got %q", issuer, p.Issuer)
	}

	neverCanceledContext := gooidc.ClientContext(ctx, httpClient)
	return gooidc.NewRemoteKeySet(neverCanceledContext, p.JWKSURL), nil
}

// newStaticKeySet returns a KeySet that can validate JSON web tokens.
func newStaticKeySet(jwks []byte, algs []string) (gooidc.KeySet, error) {
	pubKeys, err := loadKey(jwks)
	if err != nil {
		return nil, err
	}

	signatureAlgorithms := make([]jose.SignatureAlgorithm, 0, len(algs))
	for _, a := range algs {
		signatureAlgorithms = append(signatureAlgorithms, jose.SignatureAlgorithm(a))
	}
	return &staticKeySet{keys: pubKeys, signatureAlgorithms: signatureAlgorithms}, nil
}

func unmarshalResp(r *http.Response, body []byte, v any) error {
	err := json.Unmarshal(body, &v)
	if err == nil {
		return nil
	}
	ct := r.Header.Get("Content-Type")
	mediaType, _, parseErr := mime.ParseMediaType(ct)
	if parseErr == nil && mediaType == "application/json" {
		return fmt.Errorf("got Content-Type = application/json, but could not unmarshal as JSON: %v", err)
	}
	return fmt.Errorf("expected Content-Type = application/json, got %q: %v", ct, err)
}

// loadKey parses the jwks key Set, and returns the available keys.
func loadKey(jwks []byte) ([]jose.JSONWebKey, error) {
	keySet := jose.JSONWebKeySet{}

	err := json.Unmarshal(jwks, &keySet)
	if err != nil {
		return nil, err
	}

	return keySet.Keys, nil
}
