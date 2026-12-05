// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package authentication

import (
	"fmt"
	"sync"

	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
)

var _ = Describe("Union authenticator registry", func() {
	const (
		issuer1     = "https://issuer1"
		issuer2     = "https://issuer2"
		handlerKey1 = "my-unique-name-1"
		handlerKey2 = "my-unique-name-2"
		handlerKey3 = "my-unique-name-3"
	)

	// registryFrom builds a complete registry content map in the same shape the
	// controller would produce, preserving the given per-issuer order.
	registryFrom := func(entries map[string][]*authenticatorInfo) map[string][]*authenticatorInfo {
		out := map[string][]*authenticatorInfo{}
		for issuer, infos := range entries {
			out[issuer] = append([]*authenticatorInfo(nil), infos...)
		}
		return out
	}

	info := func(name string) *authenticatorInfo {
		return &authenticatorInfo{name: name, uid: types.UID(name + "-uid")}
	}

	verifyRegistryContains := func(u *unionAuthTokenHandler, issuer string, expectedNames ...string) {
		registry := u.registry.Load()
		handlers, ok := registry.issuerHandlers[issuer]
		Expect(ok).To(BeTrue())
		names := make([]string, 0, len(handlers))
		for _, h := range handlers {
			names = append(names, h.name)
		}
		Expect(names).To(Equal(expectedNames))
	}

	verifyRegistryDoesNotContain := func(u *unionAuthTokenHandler, issuer, name string) {
		registry := u.registry.Load()
		for _, h := range registry.issuerHandlers[issuer] {
			Expect(h.name).NotTo(Equal(name))
		}
	}

	Context("Publishing complete registries", func() {
		It("should start with an empty registry at version 0", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(0)))
			Expect(unionHandler.registry.Load().issuerHandlers).To(BeEmpty())
		})

		It("should publish the first registry with version 1", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
			}))).To(Succeed())

			Expect(unionHandler.RegistryVersion()).To(Equal(int64(1)))
			verifyRegistryContains(unionHandler, issuer1, handlerKey1)
		})

		It("should replace the whole registry atomically on each successful rebuild", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
				issuer2: {info(handlerKey3)},
			}))).To(Succeed())
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(1)))

			// The second content drops issuer2 and adds a second provider for issuer1.
			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1), info(handlerKey2)},
			}))).To(Succeed())
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(2)))

			verifyRegistryContains(unionHandler, issuer1, handlerKey1, handlerKey2)
			Expect(unionHandler.registry.Load().issuerHandlers).NotTo(HaveKey(issuer2))
		})

		It("must not leave stale entries behind when an issuer is moved or a resource is deleted", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
				issuer2: {info(handlerKey2), info(handlerKey3)},
			}))).To(Succeed())

			// handlerKey2 moves from issuer2 to issuer1; handlerKey3 is deleted.
			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1), info(handlerKey2)},
			}))).To(Succeed())

			verifyRegistryContains(unionHandler, issuer1, handlerKey1, handlerKey2)
			verifyRegistryDoesNotContain(unionHandler, issuer2, handlerKey2)
			verifyRegistryDoesNotContain(unionHandler, issuer2, handlerKey3)
			Expect(unionHandler.registry.Load().issuerHandlers).NotTo(HaveKey(issuer2))
		})

		It("should keep the previous registry and version when no commit happens after a failed rebuild", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
			}))).To(Succeed())
			versionBeforeFailure := unionHandler.RegistryVersion()

			// Simulate a failed rebuild: the replacement content is built but never
			// committed because construction of one authenticator failed.
			discarded := registryFrom(map[string][]*authenticatorInfo{
				issuer2: {info(handlerKey2)},
			})
			_ = discarded

			Expect(unionHandler.RegistryVersion()).To(Equal(versionBeforeFailure))
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(1)))
			verifyRegistryContains(unionHandler, issuer1, handlerKey1)
			Expect(unionHandler.registry.Load().issuerHandlers).NotTo(HaveKey(issuer2))

			// A later successful rebuild must use a strictly greater version.
			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
				issuer2: {info(handlerKey2)},
			}))).To(Succeed())
			Expect(unionHandler.RegistryVersion()).To(BeNumerically(">", versionBeforeFailure))
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(2)))
		})

		It("should monotonically increase versions under concurrent commits", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())
			const iterations = 100

			wg := sync.WaitGroup{}
			for i := 0; i < iterations; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					content := registryFrom(map[string][]*authenticatorInfo{
						issuer1: {info(fmt.Sprintf("t%v", i))},
					})
					Expect(unionHandler.commit(content)).To(Succeed())
				}(i)
			}
			wg.Wait()

			// Every successful commit increments the version exactly once, so the
			// final version reflects the number of completed rebuilds and never
			// goes backwards or repeats.
			Expect(unionHandler.RegistryVersion()).To(Equal(int64(iterations)))
		})

		It("should keep the attempt order of providers for an issuer stable", func() {
			unionHandler := newUnionAuthTokenHandler(lifecycle.NewGate())

			content := registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey3), info(handlerKey1), info(handlerKey2)},
			})
			Expect(unionHandler.commit(content)).To(Succeed())

			for i := 0; i < 5; i++ {
				registry := unionHandler.registry.Load()
				Expect(registry.issuerHandlers[issuer1]).To(HaveLen(3))
				Expect(registry.issuerHandlers[issuer1][0].name).To(Equal(handlerKey3))
				Expect(registry.issuerHandlers[issuer1][1].name).To(Equal(handlerKey1))
				Expect(registry.issuerHandlers[issuer1][2].name).To(Equal(handlerKey2))
			}
		})
	})

	Context("Shutdown behavior", func() {
		It("should reject commits and freeze the version after shutdown starts", func() {
			gate := lifecycle.NewGate()
			unionHandler := newUnionAuthTokenHandler(gate)

			Expect(unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer1: {info(handlerKey1)},
			}))).To(Succeed())
			versionAtShutdown := unionHandler.RegistryVersion()

			unionHandler.markShuttingDown()
			Expect(gate.ShuttingDown()).To(BeTrue())

			err := unionHandler.commit(registryFrom(map[string][]*authenticatorInfo{
				issuer2: {info(handlerKey2)},
			}))
			Expect(err).To(MatchError(errShuttingDown))

			// No rebuild result is written after shutdown started.
			Expect(unionHandler.RegistryVersion()).To(Equal(versionAtShutdown))
			Expect(unionHandler.registry.Load().issuerHandlers).NotTo(HaveKey(issuer2))
			verifyRegistryContains(unionHandler, issuer1, handlerKey1)
		})
	})
})
