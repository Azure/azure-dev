// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package ioc

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// runConcurrently starts first and second together and waits for both to finish.
func runConcurrently(first func(), second func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		first()
	})
	wg.Go(func() {
		<-start
		second()
	})
	close(start)
	wg.Wait()
}

func TestConcurrentProviderRegistration(t *testing.T) {
	container := NewNestedContainer(nil)
	type provisioningProvider struct{}
	type generationProvider struct{}

	var provisioningErr, generationErr error
	runConcurrently(func() {
		provisioningErr = container.RegisterNamedTransient("resources", func() provisioningProvider {
			return provisioningProvider{}
		})
	}, func() {
		generationErr = container.RegisterNamedTransient("infra-generation:resources", func() generationProvider {
			return generationProvider{}
		})
	})

	require.NoError(t, provisioningErr)
	require.NoError(t, generationErr)

	var provisioning provisioningProvider
	require.NoError(t, container.ResolveNamed("resources", &provisioning))
	var generation generationProvider
	require.NoError(t, container.ResolveNamed("infra-generation:resources", &generation))
}

func TestRegisterNewTypeWhileResolvingUnrelatedType(t *testing.T) {
	container := NewNestedContainer(nil)
	type existingService struct{}
	type newService struct{}
	RegisterInstance(container, existingService{})

	var registerErr, resolveErr error
	runConcurrently(func() {
		registerErr = container.RegisterNamedTransient("extension", func() newService { return newService{} })
	}, func() {
		var service existingService
		resolveErr = container.Resolve(&service)
	})

	require.NoError(t, registerErr)
	require.NoError(t, resolveErr)
}

func TestRegisterWhileResolvingSameType(t *testing.T) {
	container := NewNestedContainer(nil)
	type provider struct{ name string }
	RegisterNamedInstance(container, "builtin", provider{name: "builtin"})

	var registerErr, resolveErr error
	var resolved provider
	runConcurrently(func() {
		registerErr = container.RegisterNamedTransient("extension", func() provider { return provider{name: "extension"} })
	}, func() {
		resolveErr = container.ResolveNamed("builtin", &resolved)
	})

	require.NoError(t, registerErr)
	require.NoError(t, resolveErr)
	require.Equal(t, "builtin", resolved.name)
}

func TestNewScopeWhileRegistering(t *testing.T) {
	container := NewNestedContainer(nil)
	type scopedService struct{}
	type prerequisite struct{}
	type newService int
	container.MustRegisterScoped(func() scopedService { return scopedService{} })

	var concurrentScope *NestedContainer
	var registerErr, scopeErr error
	runConcurrently(func() {
		registerErr = container.RegisterTransient(func() prerequisite { return prerequisite{} })
		if registerErr != nil {
			return
		}
		registerErr = container.RegisterScoped(func() *newService { return new(newService) })
	}, func() {
		concurrentScope, scopeErr = container.NewScope()
	})

	require.NoError(t, registerErr)
	require.NoError(t, scopeErr)

	var parentInstance *newService
	require.NoError(t, container.Resolve(&parentInstance))
	require.NotNil(t, parentInstance)

	// Either the scope missed the concurrent registration or it got its own instance.
	var concurrentInstance *newService
	if err := concurrentScope.Resolve(&concurrentInstance); err != nil {
		require.ErrorIs(t, err, ErrResolveInstance)
	} else {
		require.NotNil(t, concurrentInstance)
		require.NotSame(t, parentInstance, concurrentInstance)
		var earlier prerequisite
		require.NoError(t, concurrentScope.Resolve(&earlier), "the scope must include earlier registrations")
	}

	laterScope, err := container.NewScope()
	require.NoError(t, err)
	var laterInstance *newService
	require.NoError(t, laterScope.Resolve(&laterInstance))
	require.NotNil(t, laterInstance)
	require.NotSame(t, parentInstance, laterInstance)
}

func TestResolveNamedCanRegisterIntoSameContainer(t *testing.T) {
	c := NewNestedContainer(nil)
	c.MustRegisterNamedTransient("provider", func() (string, error) {
		return "provider", c.RegisterTransient(func() int { return 42 })
	})

	var provider string
	require.NoError(t, c.ResolveNamed("provider", &provider))
	require.Equal(t, "provider", provider)

	var number int
	require.NoError(t, c.Resolve(&number))
	require.Equal(t, 42, number)
}

func TestEagerRegistrationPublishesConcurrentRegistrations(t *testing.T) {
	c := NewNestedContainer(nil)
	type eagerService struct{}
	type lazyService struct{}

	var eagerErr, lazyErr error
	runConcurrently(func() {
		eagerErr = c.RegisterSingletonAndInvoke(func() eagerService { return eagerService{} })
	}, func() {
		lazyErr = c.RegisterTransient(func() lazyService { return lazyService{} })
	})

	require.NoError(t, eagerErr)
	require.NoError(t, lazyErr)

	var eager eagerService
	require.NoError(t, c.Resolve(&eager))
	var lazy lazyService
	require.NoError(t, c.Resolve(&lazy))
}

func TestFailedEagerReplacementKeepsPriorBinding(t *testing.T) {
	c := NewNestedContainer(nil)
	type service struct{ name string }
	prior := new(service{name: "prior"})
	RegisterInstance(c, prior)

	resolverErr := errors.New("replacement failed")
	err := c.RegisterSingletonAndInvoke(func() (*service, error) {
		return nil, resolverErr
	})
	require.ErrorIs(t, err, resolverErr)

	var resolved *service
	require.NoError(t, c.Resolve(&resolved))
	require.Same(t, prior, resolved)
}

func TestEagerReplacementResolvesPriorBindingThroughTransient(t *testing.T) {
	c := NewNestedContainer(nil)
	type service struct{ name string }
	type dependency struct{ service *service }
	RegisterInstance(c, new(service{name: "prior"}))
	c.MustRegisterTransient(func(s *service) dependency { return dependency{service: s} })

	require.NoError(t, c.RegisterSingletonAndInvoke(func(dep dependency) *service {
		return new(service{name: dep.service.name + " replacement"})
	}))

	var resolved *service
	require.NoError(t, c.Resolve(&resolved))
	require.Equal(t, "prior replacement", resolved.name)
}
