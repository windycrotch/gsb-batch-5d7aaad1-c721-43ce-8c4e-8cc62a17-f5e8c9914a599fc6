// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

// +kubebuilder:docs-gen:collapse=Apache License

package authentication

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	mock "github.com/gardener/oidc-webhook-authenticator/test/integration/mock"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"
)

// This file groups the controller tests that exercise the JWKS handling, the
// remote key set retrieval and the token expiration requirements. These code
// paths are independent of the atomic registry rebuild mechanism.
var _ = Describe("OpenIDConnect controller key sets and token expiration", func() {
	ctx := context.Background()
	log := logr.Discard()

	sign := func(claims map[string]any) (string, error) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return "", err
		}
		privateKey := jose.JSONWebKey{Key: key, KeyID: "", Algorithm: string(jose.RS256), Use: "sig"}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privateKey}, (&jose.SignerOptions{}).WithType("JWT"))
		if err != nil {
			return "", err
		}
		return jwt.Signed(signer).Claims(claims).Serialize()
	}

	Describe("Use a mocked identity provider", func() {
		var idp *mock.OIDCIdentityServer

		BeforeEach(func() {
			var err error
			idp, err = mock.NewIdentityServer("test-idp", 1)
			Expect(err).NotTo(HaveOccurred())
			err = idp.Start()
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			Expect(idp.Stop(ctx)).To(Succeed())
		})

		Describe("Construct a static JWKS key Set", func() {
			Context("VerifySignature of a valid jwt", func() {
				It("verification should succeed", func() {
					jwks, err := idp.PublicKeySetAsBytes()
					Expect(err).NotTo(HaveOccurred())
					staticKeySet, err := newStaticKeySet(jwks, []string{"RS256"})
					Expect(err).NotTo(HaveOccurred())
					Expect(staticKeySet).NotTo(BeNil())

					claims := map[string]any{
						"someclaim": "somevalue",
					}
					token, err := idp.Sign(0, claims)
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).NotTo(HaveOccurred())
					Expect(payload).To(Equal([]byte(`{"someclaim":"somevalue"}`)))
				})
			})

			Context("VerifySignature of a valid jwt without kid header", func() {
				It("verification should succeed", func() {
					key1, err := rsa.GenerateKey(rand.Reader, 2048)
					Expect(err).NotTo(HaveOccurred())
					key2, err := rsa.GenerateKey(rand.Reader, 2048)
					Expect(err).NotTo(HaveOccurred())

					jwks, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
						{Key: key1.Public(), KeyID: "key-1", Algorithm: string(jose.RS256), Use: "sig"},
						{Key: key2.Public(), KeyID: "key-2", Algorithm: string(jose.RS256), Use: "sig"},
					}})
					Expect(err).NotTo(HaveOccurred())

					staticKeySet, err := newStaticKeySet(jwks, []string{"RS256"})
					Expect(err).NotTo(HaveOccurred())

					signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key2}, (&jose.SignerOptions{}).WithType("JWT"))
					Expect(err).NotTo(HaveOccurred())
					token, err := jwt.Signed(signer).Claims(map[string]any{"someclaim": "somevalue"}).Serialize()
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).NotTo(HaveOccurred())
					Expect(payload).To(Equal([]byte(`{"someclaim":"somevalue"}`)))
				})
			})

			Context("Verify Signature of an invalid jwt", func() {
				It("verification should fail because of not matching kid", func() {
					idp1, err := mock.NewIdentityServer("test-idp", 1)
					Expect(err).NotTo(HaveOccurred())
					err = idp1.Start()
					Expect(err).NotTo(HaveOccurred())
					defer stopIDP(ctx, idp1)

					jwks, err := idp.PublicKeySetAsBytes()
					Expect(err).NotTo(HaveOccurred())

					staticKeySet, err := newStaticKeySet(jwks, []string{"RS256"})
					Expect(err).NotTo(HaveOccurred())
					Expect(staticKeySet).NotTo(BeNil())

					claims := map[string]any{
						"someclaim": "somevalue",
					}
					token, err := idp1.Sign(0, claims)
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("no keys matches jwk keyid"))
					Expect(payload).To(BeNil())
				})

				It("verification should fail because no key verifies a jwt without kid header", func() {
					jwks, err := idp.PublicKeySetAsBytes()
					Expect(err).NotTo(HaveOccurred())

					staticKeySet, err := newStaticKeySet(jwks, []string{"RS256"})
					Expect(err).NotTo(HaveOccurred())

					key, err := rsa.GenerateKey(rand.Reader, 2048)
					Expect(err).NotTo(HaveOccurred())
					signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
					Expect(err).NotTo(HaveOccurred())
					token, err := jwt.Signed(signer).Claims(map[string]any{"someclaim": "somevalue"}).Serialize()
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).NotTo(ContainSubstring("no keys matches jwk keyid"))
					Expect(payload).To(BeNil())
				})

				It("verification should fail because signature is invalid for the matching kid", func() {
					key1, err := rsa.GenerateKey(rand.Reader, 2048)
					Expect(err).NotTo(HaveOccurred())

					jwks, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
						{Key: key1.Public(), KeyID: "key-1", Algorithm: string(jose.RS256), Use: "sig"},
					}})
					Expect(err).NotTo(HaveOccurred())

					staticKeySet, err := newStaticKeySet(jwks, []string{"RS256"})
					Expect(err).NotTo(HaveOccurred())

					key2, err := rsa.GenerateKey(rand.Reader, 2048)
					Expect(err).NotTo(HaveOccurred())

					opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "key-1")
					signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key2}, opts)
					Expect(err).NotTo(HaveOccurred())
					token, err := jwt.Signed(signer).Claims(map[string]any{"someclaim": "somevalue"}).Serialize()
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).NotTo(ContainSubstring("no keys matches jwk keyid"))
					Expect(payload).To(BeNil())
				})

				It("verification should fail because of not supported signature algorithm", func() {
					idp1, err := mock.NewIdentityServer("test-idp", 1)
					Expect(err).NotTo(HaveOccurred())
					err = idp1.Start()
					Expect(err).NotTo(HaveOccurred())
					defer stopIDP(ctx, idp1)

					jwks, err := idp.PublicKeySetAsBytes()
					Expect(err).NotTo(HaveOccurred())

					staticKeySet, err := newStaticKeySet(jwks, []string{"RS384"})
					Expect(err).NotTo(HaveOccurred())
					Expect(staticKeySet).NotTo(BeNil())

					claims := map[string]any{
						"someclaim": "somevalue",
					}
					token, err := idp1.Sign(0, claims)
					Expect(err).NotTo(HaveOccurred())

					payload, err := staticKeySet.VerifySignature(ctx, token)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("unexpected signature algorithm \"RS256\"; expected [\"RS384\"]"))
					Expect(payload).To(BeNil())
				})
			})
		})

		Describe("retrieving the JWKS key Set", func() {
			Context("request to IDP server without valid CA certificate", func() {
				It("request should fail", func() {
					containsAnyOf := func(s string, anyOf []string) bool {
						for _, v := range anyOf {
							if strings.Contains(s, v) {
								return true
							}
						}
						return false
					}

					Eventually(func() bool {
						keySet, err := remoteKeySet(ctx, log, fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort), nil)
						if err == nil {
							return false
						}
						// Different errors are returned depending on the OS since go 1.18
						// See a similar issue here https://github.com/golang/go/issues/51991
						expectedAnyOf := []string{"certificate is not trusted", "certificate signed by unknown authority"}
						return containsAnyOf(err.Error(), expectedAnyOf) && keySet == nil
					}, time.Second*10, time.Second).Should(BeTrue())
				})
			})

			Context("request to IDP server with valid CA certificate", func() {
				It("request should succeed", func() {
					serverURL := fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort)
					Eventually(func() bool {
						keySet, err := remoteKeySet(ctx, log, serverURL, idp.CA())
						if err != nil {
							return false
						}
						keySetString := fmt.Sprintf("%#v", keySet)
						return strings.Contains(keySetString, serverURL)
					}, time.Second*10, time.Second).Should(BeTrue())
				})
				It("request should succeed and token should be verified without errors", func() {
					serverURL := fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort)
					Eventually(func() bool {
						keySet, err := remoteKeySet(ctx, log, serverURL, idp.CA())
						if err != nil {
							return false
						}

						claims := map[string]any{
							"someclaim": "somevalue",
						}
						token, err := idp.Sign(0, claims)
						if err != nil {
							return false
						}
						payload, err := keySet.VerifySignature(ctx, token)
						if err != nil {
							return false
						}

						unmarshaledResp := map[string]string{}
						err = json.Unmarshal(payload, &unmarshaledResp)
						if err != nil {
							return false
						}
						return len(unmarshaledResp) == 1 && unmarshaledResp["someclaim"] == "somevalue"
					}, time.Second*10, time.Second).Should(BeTrue())
				})
				It("request should fail because of not matching issuer URL", func() {
					requestedURL := fmt.Sprintf("https://localhost:%v/", idp.ServerSecurePort)
					serverURL := fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort)
					Eventually(func() bool {
						keySet, err := remoteKeySet(ctx, log, requestedURL, idp.CA())
						if err != nil {
							expectedError := fmt.Sprintf(`oidc: issuer did not match the issuer returned by provider, expected "%s/" got "%s"`, serverURL, serverURL)
							return keySet == nil && err.Error() == expectedError
						}
						return false
					}, time.Second*10, time.Second).Should(BeTrue())
				})
			})
		})
	})

	DescribeTable("Check token expiration validity requirements (allowed)",
		func(tokenValidForSeconds int64, maxTokenValiditySeconds *int64) {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"iat": now.Unix(),
				"exp": now.Add(time.Second * time.Duration(tokenValidForSeconds)).Unix(),
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, maxTokenValiditySeconds)
			Expect(err).NotTo(HaveOccurred())
			Expect(fulfilled).To(BeTrue())
		},

		Entry("token issued for the exact max validity seconds", int64(10), ptr.To[int64](10)),
		Entry("token issued for less than the max validity seconds", int64(10), ptr.To[int64](50)),
		Entry("no max validity seconds configured", int64(10), nil),
	)

	DescribeTable("Check token expiration validity requirements (denied)",
		func(tokenValidForSeconds int64, maxTokenValiditySeconds *int64, expectedError string) {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"iat": now.Unix(),
				"exp": now.Add(time.Second * time.Duration(tokenValidForSeconds)).Unix(),
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, maxTokenValiditySeconds)
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal(expectedError))
		},

		Entry("max validity seconds is negative", int64(10), ptr.To[int64](-1), "max validity seconds of a token should not be negative"),
		Entry("token exp is before iat", int64(-1), ptr.To[int64](20), "iat is equal or greater than exp claim"),
		Entry("token exp is the exact iat", int64(0), ptr.To[int64](20), "iat is equal or greater than exp claim"),
		Entry("token issued for greater validity than the allowed", int64(20), ptr.To[int64](10), "token is issued with greater validity than the max allowed"),
	)

	Describe("Check token expiration validity requirements (special cases)", func() {
		It("should fail because of missing iat claim", func() {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"exp": now.Add(time.Second * 10).Unix(),
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, ptr.To[int64](10))
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal("cannot retrieve iat claim"))
		})

		It("should fail because of missing exp claim", func() {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"iat": now.Unix(),
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, ptr.To[int64](10))
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal("cannot retrieve exp claim"))
		})

		It("should fail because of negative iat claim", func() {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"exp": now.Unix(),
				"iat": -1,
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, ptr.To[int64](10))
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal("iat claim value should be positive"))
		})

		It("should fail because of negative exp claim", func() {
			now := time.Now()
			token, err := sign(map[string]any{
				"iss": "https://issuer1",
				"exp": -1,
				"iat": now.Unix(),
			})
			Expect(err).NotTo(HaveOccurred())
			fulfilled, err := areExpirationRequirementsFulfilled(token, ptr.To[int64](10))
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal("exp claim value should be positive"))
		})

		It("should fail because the passed argument is not a jwt", func() {
			fulfilled, err := areExpirationRequirementsFulfilled("notajwt", ptr.To[int64](10))
			Expect(err).To(HaveOccurred())
			Expect(fulfilled).To(BeFalse())
			Expect(err.Error()).To(Equal("cannot parse jwt token"))
		})
	})

	Describe("Use a mocked identity provider offering specific TLS version", func() {
		It("request should fail because offered TLS version is < 1.2", func() {
			idp, err := mock.NewIdentityServer("test-idp", 1)
			defer stopIDP(ctx, idp)
			Expect(err).NotTo(HaveOccurred())
			err = idp.StartWithMaxTLSVersion(tls.VersionTLS11)
			Expect(err).NotTo(HaveOccurred())

			serverURL := fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort)
			Eventually(func() bool {
				keySet, err := remoteKeySet(ctx, log, serverURL, idp.CA())
				if err != nil {
					expectedError := fmt.Sprintf(`Get "%s/.well-known/openid-configuration": remote error: tls: protocol version not supported`, serverURL)
					return keySet == nil && err.Error() == expectedError
				}
				return false
			}, time.Second*10, time.Second).Should(BeTrue())
		})

		It("request should succeed because offered TLS version is >= 1.2", func() {
			idp, err := mock.NewIdentityServer("test-idp", 1)
			defer stopIDP(ctx, idp)
			Expect(err).NotTo(HaveOccurred())
			err = idp.StartWithMaxTLSVersion(tls.VersionTLS12)
			Expect(err).NotTo(HaveOccurred())

			serverURL := fmt.Sprintf("https://localhost:%v", idp.ServerSecurePort)
			Eventually(func() bool {
				keySet, err := remoteKeySet(ctx, log, serverURL, idp.CA())
				if err != nil {
					return false
				}
				keySetString := fmt.Sprintf("%#v", keySet)
				return strings.Contains(keySetString, serverURL)
			}, time.Second*10, time.Second).Should(BeTrue())
		})
	})
})
