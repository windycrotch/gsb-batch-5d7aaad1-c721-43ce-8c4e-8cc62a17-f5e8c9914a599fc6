// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

// +kubebuilder:docs-gen:collapse=Apache License

package authentication

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	authenticationv1alpha1 "github.com/gardener/oidc-webhook-authenticator/apis/authentication/v1alpha1"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	mock "github.com/gardener/oidc-webhook-authenticator/test/integration/mock"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// +kubebuilder:docs-gen:collapse=Imports
type mockAuthRequestHandler struct {
	returnUser      user.Info
	isAuthenticated bool
	issuerURL       string
	err             error
}

func (mock *mockAuthRequestHandler) AuthenticateToken(_ context.Context, _ string) (*authenticator.Response, bool, error) {
	return &authenticator.Response{User: mock.returnUser}, mock.isAuthenticated, mock.err
}

func stopIDP(ctx context.Context, idp *mock.OIDCIdentityServer) {
	err := idp.Stop(ctx)
	Expect(err).NotTo(HaveOccurred())
}

// registerInfo publishes a registry containing the given authenticators via a
// single successful commit and returns the now effective version.
func registerInfo(u *unionAuthTokenHandler, entries map[string][]*authenticatorInfo) int64 {
	Expect(u.commit(entries)).To(Succeed())
	return u.RegistryVersion()
}

// expectedExtra builds the extra map expected on a successful authentication
// response served by the given registry version.
func expectedExtra(version int64, name string, uid types.UID, extra map[string][]string) map[string][]string {
	result := map[string][]string{
		"gardener.cloud/authenticator/name": {name},
		"gardener.cloud/authenticator/uid":  {string(uid)},
		RegistryVersionExtraKey:             {strconv.FormatInt(version, 10)},
	}
	for k, v := range extra {
		result[k] = v
	}
	return result
}

var _ = Describe("OpenIDConnect controller", func() {
	ctx := context.Background()
	log := logr.Discard()
	sign := func(claims map[string]any) (string, error) {
		privateKey := jose.JSONWebKey{}
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return "", err
		}

		privateKey = jose.JSONWebKey{Key: key, KeyID: "", Algorithm: string(jose.RS256), Use: "sig"}
		thumb, err := privateKey.Thumbprint(crypto.SHA256)
		if err != nil {
			return "", err
		}
		kid := base64.URLEncoding.EncodeToString(thumb)
		privateKey.KeyID = kid

		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privateKey}, (&jose.SignerOptions{}).WithType("JWT"))
		if err != nil {
			return "", err
		}

		builder := jwt.Signed(signer)
		token, err := builder.Claims(claims).Serialize()
		if err != nil {
			return "", err
		}
		return token, nil
	}

	Describe("Reconcile OpenIDConnect", func() {
		var (
			reconciler *OpenIDConnectReconciler
			fakeClient client.Client

			oidc          *authenticationv1alpha1.OpenIDConnect
			oidcObjectKey client.ObjectKey
		)

		BeforeEach(func() {
			scheme := runtime.NewScheme()
			Expect(authenticationv1alpha1.AddToScheme(scheme)).To(Succeed())

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler = &OpenIDConnectReconciler{
				Client:       fakeClient,
				Log:          log,
				Scheme:       scheme,
				Gate:         lifecycle.NewGate(),
				ResyncPeriod: time.Hour,
			}
			reconciler.unionAuthTokenHandler = newUnionAuthTokenHandler(reconciler.Gate)

			oidc = &authenticationv1alpha1.OpenIDConnect{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-oidc",
				},
				Spec: authenticationv1alpha1.OIDCAuthenticationSpec{
					IssuerURL:                 "https://example.com",
					ClientID:                  "example-client",
					UsernameClaim:             ptr.To("sub"),
					UsernamePrefix:            ptr.To("oidc:"),
					GroupsClaim:               ptr.To("groups"),
					GroupsPrefix:              ptr.To("oidc-groups:"),
					MaxTokenExpirationSeconds: ptr.To[int64](3600),
					JWKS: authenticationv1alpha1.JWKSSpec{
						Keys: []byte(`{"keys":[{"kty":"RSA","kid":"test-key","use":"sig","alg":"RS256","n":"sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1","e":"AQAB"}]}`),
					},
				},
			}
			oidcObjectKey = client.ObjectKey{Name: oidc.Name}
		})

		It("should reconcile an OpenIDConnect resource with clientID successfully and publish version 1", func() {
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())

			req := ctrl.Request{NamespacedName: oidcObjectKey}
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{RequeueAfter: time.Hour}))
			Expect(reconciler.RegistryVersion()).To(Equal(int64(1)))
			Expect(reconciler.registry.Load().issuerHandlers).To(HaveKey("https://example.com"))
		})

		It("should reconcile an OpenIDConnect resource with audiences successfully", func() {
			oidc.Spec.ClientID = ""
			oidc.Spec.Audiences = []string{"example-audience"}
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())

			req := ctrl.Request{NamespacedName: oidcObjectKey}
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{RequeueAfter: time.Hour}))
			Expect(reconciler.RegistryVersion()).To(Equal(int64(1)))
		})

		It("should keep the previous registry when the rebuild fails and publish a greater version after recovery", func() {
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())

			req := ctrl.Request{NamespacedName: oidcObjectKey}
			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconciler.RegistryVersion()).To(Equal(int64(1)))

			// Break the static JWKS keys so that building the authenticator fails
			// deterministically, before any registry state is touched.
			Expect(fakeClient.Get(ctx, oidcObjectKey, oidc)).To(Succeed())
			oidc.Spec.JWKS.Keys = []byte(`{"keys":[{"kty":"RSA","kid":"broken","n":"!!!not-base64!!!","e":"AQAB"}]}`)
			Expect(fakeClient.Update(ctx, oidc)).To(Succeed())

			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(10 * time.Second))

			// The failed rebuild must not have changed the effective registry.
			Expect(reconciler.RegistryVersion()).To(Equal(int64(1)))
			Expect(reconciler.registry.Load().issuerHandlers).To(HaveKey("https://example.com"))

			// Recover and reconcile again: the new version is strictly greater and
			// never repeats the pre-failure number.
			Expect(fakeClient.Get(ctx, oidcObjectKey, oidc)).To(Succeed())
			oidc.Spec.JWKS.Keys = []byte(`{"keys":[{"kty":"RSA","kid":"test-key","use":"sig","alg":"RS256","n":"sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1","e":"AQAB"}]}`)
			Expect(fakeClient.Update(ctx, oidc)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconciler.RegistryVersion()).To(Equal(int64(2)))
		})

		It("should not publish anything when building the single authenticator fails", func() {
			// An unparseable static JWKS key set makes the build fail before commit.
			oidc.Spec.JWKS.Keys = []byte(`{"keys":[{"kty":"RSA","kid":"broken","n":"!!!not-base64!!!","e":"AQAB"}]}`)
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())

			req := ctrl.Request{NamespacedName: oidcObjectKey}
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{RequeueAfter: 10 * time.Second}))
			// Nothing was published while the build failed.
			Expect(reconciler.RegistryVersion()).To(Equal(int64(0)))
			Expect(reconciler.registry.Load().issuerHandlers).To(BeEmpty())
		})

		It("should remove a deleted resource from the freshly built registry", func() {
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())
			req := ctrl.Request{NamespacedName: oidcObjectKey}
			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconciler.RegistryVersion()).To(Equal(int64(1)))

			Expect(fakeClient.Delete(ctx, oidc)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			Expect(reconciler.RegistryVersion()).To(Equal(int64(2)))
			Expect(reconciler.registry.Load().issuerHandlers).To(BeEmpty())
		})

		It("should not commit a rebuild result once shutdown has started", func() {
			Expect(fakeClient.Create(ctx, oidc)).To(Succeed())
			reconciler.MarkShuttingDown()

			req := ctrl.Request{NamespacedName: oidcObjectKey}
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(reconciler.RegistryVersion()).To(Equal(int64(0)))
			Expect(reconciler.registry.Load().issuerHandlers).To(BeEmpty())
		})
	})

	Describe("buildRegistry deterministic ordering", func() {
		validJWKS := []byte(`{"keys":[{"kty":"RSA","kid":"test-key","use":"sig","alg":"RS256","n":"sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1sXch6KJc0mX1","e":"AQAB"}]}`)
		issuer := "https://shared-issuer.example.com"

		newConfig := func(name string) authenticationv1alpha1.OpenIDConnect {
			return authenticationv1alpha1.OpenIDConnect{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: authenticationv1alpha1.OIDCAuthenticationSpec{
					IssuerURL:     issuer,
					Audiences:     []string{"aud"},
					UsernameClaim: ptr.To("sub"),
					JWKS:          authenticationv1alpha1.JWKSSpec{Keys: validJWKS},
				},
			}
		}

		It("orders providers of the same issuer by resource name independently of input order", func() {
			scheme := runtime.NewScheme()
			Expect(authenticationv1alpha1.AddToScheme(scheme)).To(Succeed())
			r := &OpenIDConnectReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
				Log:    log,
				Scheme: scheme,
				Gate:   lifecycle.NewGate(),
			}
			r.unionAuthTokenHandler = newUnionAuthTokenHandler(r.Gate)

			// Feed resources in a deliberately shuffled order.
			configs := []authenticationv1alpha1.OpenIDConnect{
				newConfig("zeta"),
				newConfig("alpha"),
				newConfig("mid"),
			}

			built, err := r.buildRegistry(ctx, log, configs)
			Expect(err).NotTo(HaveOccurred())
			Expect(built).To(HaveKey(issuer))

			names := make([]string, 0, len(built[issuer]))
			for _, info := range built[issuer] {
				names = append(names, info.name)
			}
			Expect(names).To(Equal([]string{"alpha", "mid", "zeta"}))

			// Rebuilding from a different input order must yield the same order.
			shuffled := []authenticationv1alpha1.OpenIDConnect{configs[1], configs[2], configs[0]}
			built2, err := r.buildRegistry(ctx, log, shuffled)
			Expect(err).NotTo(HaveOccurred())
			names2 := make([]string, 0, len(built2[issuer]))
			for _, info := range built2[issuer] {
				names2 = append(names2, info.name)
			}
			Expect(names2).To(Equal(names))
		})
	})

	Describe("Authentication with Token Authentication handlers", func() {
		var (
			user1               = &user.DefaultInfo{Name: "fresh_ferret", Groups: []string{"first", "second"}, UID: "alpha"}
			user2               = &user.DefaultInfo{Name: "elegant_sheep", Groups: []string{"third", "fourth"}, UID: "beta"}
			user3               = &user.DefaultInfo{Name: "big_elephant", Groups: []string{"fifth", "sixth"}, UID: "gamma"}
			forbiddenUser       = &user.DefaultInfo{Name: "system:admin", Groups: []string{"seventh", "eight"}, UID: "delta"}
			forbiddenGroupsUser = &user.DefaultInfo{Name: "sneaky_gazelle", Groups: []string{"ninth", "system:admin"}, UID: "epsilon"}
		)

		Context("First Token Authenticator Handler Passes", func() {
			It("Authentication should succeed", func() {
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1"}
				handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: false, issuerURL: "https://issuer2"}

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: authUID}},
					"https://issuer2": {{Token: handler2, name: "2", uid: uuid.NewUUID()}},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer1",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user1
				expectedUser.Extra = expectedExtra(version, "1", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})
		})

		Context("Second Token Authenticator Handler Passes", func() {
			It("Authentication should succeed", func() {
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: false, issuerURL: "https://issuer1"}
				handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: true, issuerURL: "https://issuer2"}

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
					"https://issuer2": {{Token: handler2, name: "2", uid: authUID}},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user2
				expectedUser.Extra = expectedExtra(version, "2", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})
		})

		Context("Third Token Authenticator Handler Passes", func() {
			It("Authentication should succeed", func() {
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: false, issuerURL: "https://issuer1"}
				handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: false, issuerURL: "https://issuer2"}
				handler3 := &mockAuthRequestHandler{returnUser: user3, isAuthenticated: true, issuerURL: "https://issuer2"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
					"https://issuer2": {
						{Token: handler2, name: "2", uid: uuid.NewUUID()},
						{Token: handler3, name: "3", uid: authUID},
					},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user3
				expectedUser.Extra = expectedExtra(version, "3", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})
		})

		Context("No Token Authenticator Handler passes", func() {
			It("Authentication should fail", func() {
				handler1 := &mockAuthRequestHandler{isAuthenticated: false, issuerURL: "https://issuer1"}
				handler2 := &mockAuthRequestHandler{isAuthenticated: false, issuerURL: "https://issuer2"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

				registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
					"https://issuer2": {{Token: handler2, name: "2", uid: uuid.NewUUID()}},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})
		})

		Context("No Token Authenticator Handler available", func() {
			It("Authentication should fail", func() {
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})
		})

		Context("Invalid jwt is passed", func() {
			It("Authentication should fail", func() {
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
				})

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), "invalid")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal("cannot parse jwt token"))
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})
		})

		Context("Issuer is not present in the jwt claims", func() {
			It("Authentication should fail", func() {
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
				})

				token, err := sign(map[string]any{
					"iss_invalid": "https://issuer1",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal("cannot retrieve issuer URL"))
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})
		})

		Context("User is authenticated with system: prefix", func() {
			It("Authentication should fail because system: prefix is present in the username", func() {
				handler1 := &mockAuthRequestHandler{returnUser: forbiddenUser, isAuthenticated: true, issuerURL: "https://issuer1"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer1",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})

			It("Authentication should succeed because but groups starting with system: should be filtered", func() {
				handler1 := &mockAuthRequestHandler{returnUser: forbiddenGroupsUser, isAuthenticated: true, issuerURL: "https://issuer1"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: authUID}},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer1",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *forbiddenGroupsUser
				expectedUser.Groups = []string{"ninth"}
				expectedUser.Extra = expectedExtra(version, "1", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})
		})

		Context("Unnecessary Token Authenticator Handler errors suppressed", func() {
			It("Authentication should succeed", func() {
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer2", err: fmt.Errorf("first")}
				handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: true, issuerURL: "https://issuer2"}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer2": {
						{Token: handler1, name: "1", uid: uuid.NewUUID()},
						{Token: handler2, name: "2", uid: authUID},
					},
				})
				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user2
				expectedUser.Extra = expectedExtra(version, "2", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})
		})

		Context("Token Authenticator Handler additive errors", func() {
			It("All Authentication handlers should fail", func() {
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1", err: fmt.Errorf("first")}
				handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: false, issuerURL: "https://issuer2", err: fmt.Errorf("second")}
				handler3 := &mockAuthRequestHandler{returnUser: user3, isAuthenticated: true, issuerURL: "https://issuer2", err: fmt.Errorf("third")}
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

				registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: uuid.NewUUID()}},
					"https://issuer2": {
						{Token: handler2, name: "2", uid: uuid.NewUUID()},
						{Token: handler3, name: "3", uid: uuid.NewUUID()},
					},
				})

				token, err := sign(map[string]any{
					"iss": "https://issuer2",
				})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)

				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
			})
		})

		Context("Extra claims handling", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
			issuer1URL := "https://issuer1"
			handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: issuer1URL}
			handler2 := &mockAuthRequestHandler{returnUser: user2, isAuthenticated: false, issuerURL: "https://issuer2"}

			authUID := uuid.NewUUID()
			version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
				issuer1URL:        {{Token: handler1, name: "1", uid: authUID, extraClaims: []string{}}},
				"https://issuer2": {{Token: handler2, name: "2", uid: uuid.NewUUID()}},
			})

			claims := map[string]any{
				"iss":    issuer1URL,
				"claim1": "value1",
				"claim2": 2,
				"claim3": []any{
					"value3",
					3,
				},
				"claim5": map[string]string{
					"one": "two",
				},
				"CLAim6": "Value6",
			}

			setIssuer1ExtraClaims := func(extra []string) {
				unionHandler.registry.Load().issuerHandlers[issuer1URL][0].extraClaims = extra
			}

			It("Authentication should succeed and extra claims be empty", func() {
				setIssuer1ExtraClaims([]string{})

				token, err := sign(claims)
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user1
				expectedUser.Extra = expectedExtra(version, "1", authUID, nil)
				Expect(resp.User).To(Equal(&expectedUser))
			})

			It("Authentication should succeed and all extra claims are available", func() {
				setIssuer1ExtraClaims([]string{"claim1", "claim2", "claim3", "claim5", "CLAim6"})

				token, err := sign(claims)
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user1
				expectedUser.Extra = expectedExtra(version, "1", authUID, map[string][]string{
					"gardener.cloud/user/claim1": {"value1"},
					"gardener.cloud/user/claim2": {"2"},
					"gardener.cloud/user/claim3": {"[\"value3\",3]"},
					"gardener.cloud/user/claim5": {"{\"one\":\"two\"}"},
					"gardener.cloud/user/claim6": {"Value6"},
				})
				Expect(resp.User).To(Equal(&expectedUser))
			})

			It("Authentication should succeed and subset of extra claims are available", func() {
				setIssuer1ExtraClaims([]string{"claim1", "claim2"})

				token, err := sign(claims)
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				expectedUser := *user1
				expectedUser.Extra = expectedExtra(version, "1", authUID, map[string][]string{
					"gardener.cloud/user/claim1": {"value1"},
					"gardener.cloud/user/claim2": {"2"},
				})
				Expect(resp.User).To(Equal(&expectedUser))
			})

			It("Authentication should fail on wrong extra claims", func() {
				setIssuer1ExtraClaims([]string{"claim1", "claim4"})

				token, err := sign(claims)
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(isAuthenticated).To(BeFalse())
				Expect(resp).To(BeNil())
				Expect(err).To(BeNil())
			})
		})

		Context("Registry version in the authentication response", func() {
			It("should report the version of the snapshot that served the request and keep it consistent with name and uid", func() {
				unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
				authUID := uuid.NewUUID()
				handler1 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1"}

				version := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler1, name: "1", uid: authUID}},
				})

				token, err := sign(map[string]any{"iss": "https://issuer1"})
				Expect(err).NotTo(HaveOccurred())

				resp, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())

				extra := resp.User.GetExtra()
				Expect(extra).To(HaveKey(RegistryVersionExtraKey))
				Expect(extra[RegistryVersionExtraKey]).To(Equal([]string{strconv.FormatInt(version, 10)}))
				Expect(extra["gardener.cloud/authenticator/name"]).To(Equal([]string{"1"}))
				Expect(extra["gardener.cloud/authenticator/uid"]).To(Equal([]string{string(authUID)}))

				// A later rebuild changes the version; subsequent responses must
				// carry the new version together with the new name/uid snapshot.
				newUID := uuid.NewUUID()
				handler2 := &mockAuthRequestHandler{returnUser: user1, isAuthenticated: true, issuerURL: "https://issuer1"}
				newVersion := registerInfo(unionHandler, map[string][]*authenticatorInfo{
					"https://issuer1": {{Token: handler2, name: "1-renamed", uid: newUID}},
				})
				Expect(newVersion).To(Equal(version + 1))

				resp2, isAuthenticated, err := unionHandler.AuthenticateToken(context.Background(), token)
				Expect(err).NotTo(HaveOccurred())
				Expect(isAuthenticated).To(BeTrue())
				extra2 := resp2.User.GetExtra()
				Expect(extra2[RegistryVersionExtraKey]).To(Equal([]string{strconv.FormatInt(newVersion, 10)}))
				Expect(extra2["gardener.cloud/authenticator/name"]).To(Equal([]string{"1-renamed"}))
				Expect(extra2["gardener.cloud/authenticator/uid"]).To(Equal([]string{string(newUID)}))
			})
		})
	})
})
