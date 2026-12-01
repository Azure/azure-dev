// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// This package wraps the golobby/container package to provide support for the following:
// 1. Easier usage of lazy type resolvers and ability to register specific type instances
// 2. Support for hierarchical/nested containers to resolve types from parent containers
// 3. Helper methods for easier/streamlined usage of of the IoC container
//
// WARNING: a resolver must never register a new dependency into the container. See [NestedContainer].
package ioc

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sync"

	"github.com/golobby/container/v3"
)

var (
	// The golobby project does not support types errors,
	// but all the error messages are prefixed with `container:`
	containerErrorRegex *regexp.Regexp = regexp.MustCompile("container:")

	ErrResolveInstance error = errors.New("failed resolving instance from container")
	errInvalidResolver       = errors.New("container: the resolver must be a non-nil function with a return value")
)

// NestedContainer is an IoC container that support nested containers
// Used for more complex registration scenarios such as scop based registration/resolution.
// Registration and resolution are safe for concurrent use, except that concurrent first resolutions
// of the same singleton are not synchronized.
//
// WARNING: a resolver must NEVER register a new dependency into the container. Finish registering
// before you resolve. Registering from inside a resolver deadlocks when the resolver is run by
// [NestedContainer.RegisterSingletonAndInvoke]. In any other case, the resolution that's already
// running can't see the new registration.
type NestedContainer struct {
	// bindingsMu protects inner and scopedBindings. It is held while an eager singleton resolver runs,
	// but not while lazy resolvers run.
	bindingsMu sync.RWMutex

	// scopedBindings are bindings that we'll "replay" when we clone and create a new scope under
	// an existing container.
	scopedBindings []*binding

	// inner holds the current bindings. Registration publishes a modified copy, so a loaded map is never written.
	inner container.Container
}

// Creates a new nested container from the specified parent container
func NewNestedContainer(parent *NestedContainer) *NestedContainer {
	if parent == nil {
		return newNestedContainer(nil)
	}
	return newNestedContainer(parent.container())
}

func newNestedContainer(parentBindings container.Container) *NestedContainer {
	current := container.New()

	for registeredType, bindings := range parentBindings {
		// Clone each binding map so registering in a child cannot overwrite
		// the parent's or a sibling's registration for the same type.
		current[registeredType] = maps.Clone(bindings)
	}

	instance := &NestedContainer{inner: current}

	RegisterInstance[ServiceLocator](instance, instance)

	return instance
}

// Creates a new container with only registrations from the given container.
func NewRegistrationsOnly(from *NestedContainer) *NestedContainer {
	if from == nil {
		return newRegistrationsOnly(nil)
	}
	return newRegistrationsOnly(from.container())
}

func newRegistrationsOnly(parentBindings container.Container) *NestedContainer {
	current := container.New()

	// Reset all concrete instances by copying 'resolver' and 'isSingleton' fields
	// Reflection is necessary since *container.binding is unexported
	for key, value := range parentBindings {
		valueReflect := reflect.ValueOf(value)
		newValue := reflect.MakeMapWithSize(valueReflect.Type(), len(value))

		for name, binding := range value {
			golobbyBinding := reflect.ValueOf(binding).Elem()       // get non-exported golobby container.binding type
			newGoLobbyBinding := reflect.New(golobbyBinding.Type()) // create new instance of that type

			// HACK: these fields are not exported by golobby. We should work to remove these.
			setUnexportedField(
				newGoLobbyBinding.Elem().FieldByName("resolver"),
				getUnexportedField(golobbyBinding.FieldByName("resolver")))
			setUnexportedField(
				newGoLobbyBinding.Elem().FieldByName("isSingleton"),
				getUnexportedField(golobbyBinding.FieldByName("isSingleton")))

			newValue.SetMapIndex(reflect.ValueOf(name), newGoLobbyBinding)
		}

		reflect.ValueOf(current).SetMapIndex(reflect.ValueOf(key), newValue)
	}

	instance := &NestedContainer{inner: current}

	RegisterInstance[ServiceLocator](instance, instance)

	return instance
}

// containerResolver exposes resolution without allowing edits to the registration maps.
// Resolving may still populate a binding's singleton cache.
type containerResolver interface {
	Resolve(instance any) error // See [container.Container.Resolve] for documentation.

	// NamedResolve forwards on to [container.Container.NamedResolve].
	// NOTE: this is golobby's version, which has the args switched from our ResolveNamed()!
	NamedResolve(instance any, name string) error

	Fill(structure any) error // See [container.Container.Fill] for documentation.
	Call(resolver any) error  // See [container.Container.Call] for documentation.
}

// resolveOnlyContainer returns a snapshot for resolution only - you cannot register any new types with it.
func (c *NestedContainer) resolveOnlyContainer() containerResolver {
	return c.container()
}

// container returns the published map for copying into a child. Do not edit it in place.
func (c *NestedContainer) container() container.Container {
	c.bindingsMu.RLock()
	currentContainer := c.inner
	c.bindingsMu.RUnlock()

	return currentContainer
}

// extractResolverType returns the first result type of a non-nil resolver function.
// Valid resolver signatures are:
//
//	func() (T, error)
//	func() T
//
// Both forms can also take dependency arguments. The helper returns nil for a
// nil value, a non-function, or a function with no results.
func extractResolverType(resolveFn any) reflect.Type {
	resolver := reflect.ValueOf(resolveFn)
	if resolver.Kind() != reflect.Func || resolver.IsNil() {
		return nil
	}

	resolveType := resolver.Type()
	if resolveType.NumOut() == 0 {
		return nil
	}

	return resolveType.Out(0)
}

type registrationLifetime int

const (
	// lifetimeSingleton caches one instance that ordinary child scopes share with their parent.
	lifetimeSingleton registrationLifetime = iota

	// lifetimeScoped caches one instance per scope. Child scopes inherit the resolver, not the cached instance.
	lifetimeScoped

	// lifetimeTransient runs the resolver on every resolution without caching the result.
	lifetimeTransient
)

// register adds a lazy resolver to a copy of the registration map and publishes it on success.
// An empty name denotes an unnamed registration. Scoped resolvers are recorded for child scopes.
func (c *NestedContainer) register(resolveFn any, name string, lifetime registrationLifetime) error {
	resultType := extractResolverType(resolveFn)
	if resultType == nil {
		return errInvalidResolver
	}

	c.bindingsMu.Lock()
	defer c.bindingsMu.Unlock()

	clonedContainer := cloneForRegistration(c.inner, resultType)

	if err := c.registerByLifetimeLocked(clonedContainer, resolveFn, name, lifetime); err != nil {
		return err
	}

	c.inner = clonedContainer
	return nil
}

// cloneForRegistration also copies the per-type map that golobby will modify.
func cloneForRegistration(container container.Container, instanceType reflect.Type) container.Container {
	cloned := maps.Clone(container)
	if existing, ok := container[instanceType]; ok {
		cloned[instanceType] = maps.Clone(existing)
	}
	return cloned
}

// registerByLifetimeLocked adds the resolver to the cloned map and records scoped registrations.
// The caller must hold bindingsMu for writing.
func (c *NestedContainer) registerByLifetimeLocked(
	clonedContainer container.Container, resolveFn any, name string, lifetime registrationLifetime,
) error {
	switch lifetime {
	case lifetimeSingleton:
		if err := clonedContainer.NamedSingletonLazy(name, resolveFn); err != nil {
			return err
		}
	case lifetimeScoped:
		if err := clonedContainer.NamedSingletonLazy(name, resolveFn); err != nil {
			return err
		}
		c.scopedBindings = append(c.scopedBindings, &binding{name: name, resolver: resolveFn})
	case lifetimeTransient:
		if err := clonedContainer.NamedTransientLazy(name, resolveFn); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid registration lifetime: %d", lifetime)
	}

	return nil
}

func getUnexportedField(field reflect.Value) any {
	return reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem().Interface()
}

func setUnexportedField(field reflect.Value, value any) {
	reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).
		Elem().
		Set(reflect.ValueOf(value))
}

// Fill takes a structure and resolves fields with the tag `container:"type" or `container:"name"`.
func (c *NestedContainer) Fill(structure any) error {
	return c.resolveOnlyContainer().Fill(structure)
}

// Registers a resolver with a singleton lifetime
// Returns an error if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterSingleton(resolveFn any) error {
	return c.register(resolveFn, "", lifetimeSingleton)
}

// Registers a resolver with a singleton lifetime
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterSingleton(resolveFn any) {
	if err := c.RegisterSingleton(resolveFn); err != nil {
		panic(err)
	}
}

// RegisterSingletonAndInvoke instantiates a singleton before registering it.
// If the resolver fails, any existing registration remains in place.
// WARNING: the resolver runs while registration is locked. It must not register a new dependency, or
// call back into the container in any other way, or it deadlocks. See [NestedContainer].
func (c *NestedContainer) RegisterSingletonAndInvoke(resolveFn any) error {
	resultType := extractResolverType(resolveFn)
	if resultType == nil {
		return errInvalidResolver
	}

	c.bindingsMu.Lock()
	defer c.bindingsMu.Unlock()

	clonedContainer := cloneForRegistration(c.inner, resultType)

	// we need to lock around this call because it can (if it's the first call) mutate the
	// 'name' map (c[type][name]). To make that safe, we resolve the singleton using our
	// copy of the container and then swap it in.
	if err := clonedContainer.Singleton(resolveFn); err != nil {
		return err
	}

	c.inner = clonedContainer
	return nil
}

// Registers a named resolver with a singleton lifetime
// Returns an error if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterNamedSingleton(name string, resolveFn any) error {
	return c.register(resolveFn, name, lifetimeSingleton)
}

// Registers a named resolver with a singleton lifetime
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterNamedSingleton(name string, resolveFn any) {
	if err := c.RegisterNamedSingleton(name, resolveFn); err != nil {
		panic(err)
	}
}

// Registers a resolver with a transient lifetime (instance per resolution)
// Returns an error if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterTransient(resolveFn any) error {
	return c.register(resolveFn, "", lifetimeTransient)
}

// Registers a named resolver with a singleton lifetime and instantiates the instance
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterTransient(resolveFn any) {
	if err := c.RegisterTransient(resolveFn); err != nil {
		panic(err)
	}
}

// Registers a named resolver with a transient lifetime (instance per resolution)
// Returns an error if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterNamedTransient(name string, resolveFn any) error {
	return c.register(resolveFn, name, lifetimeTransient)
}

// Registers a named resolver with a transient lifetime (instance per resolution)
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterNamedTransient(name string, resolveFn any) {
	if err := c.RegisterNamedTransient(name, resolveFn); err != nil {
		panic(err)
	}
}

// Registers a resolver with a scoped lifetime (instance per scope)
// Ex: Each new cobra command will create a new scope
// Scoped registrations are added as singletons in the current container then are reset in any new child containers
// Returns an error if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterScoped(resolveFn any) error {
	return c.register(resolveFn, "", lifetimeScoped)
}

// Registers a resolver with a scoped lifetime (instance per scope)
// Ex: Each new cobra command will create a new scope
// Scoped registrations are added as singletons in the current container then are reset in any new child containers
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterScoped(resolveFn any) {
	if err := c.RegisterScoped(resolveFn); err != nil {
		panic(err)
	}
}

// Registers a named resolver with a scoped lifetime (instance per scope)
// Ex: Each new cobra command will create a new scope
// Scoped registrations are added as singletons in the current container then are reset in any new child containers
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) RegisterNamedScoped(name string, resolveFn any) error {
	return c.register(resolveFn, name, lifetimeScoped)
}

// Registers a named resolver with a scoped lifetime (instance per scope)
// Ex: Each new cobra command will create a new scope
// Scoped registrations are added as singletons in the current container then are reset in any new child containers
// Panics if the resolver is not valid
// WARNING: resolveFn must not register a new dependency into the container. See [NestedContainer].
func (c *NestedContainer) MustRegisterNamedScoped(name string, resolveFn any) {
	if err := c.RegisterNamedScoped(name, resolveFn); err != nil {
		panic(err)
	}
}

// Resolves an instance for the specified type
// Returns an error if the resolution fails
func (c *NestedContainer) Resolve(instance any) error {
	if err := c.resolveOnlyContainer().Resolve(instance); err != nil {
		return inspectResolveError(err)
	}

	return nil
}

// Resolves a named instance for the specified type
// Returns an error if the resolution fails
func (c *NestedContainer) ResolveNamed(name string, instance any) error {
	if err := c.resolveOnlyContainer().NamedResolve(instance, name); err != nil {
		return inspectResolveError(err)
	}

	return nil
}

// Invokes the specified function and resolves any arguments specified
// from the container resolver registrations
func (c *NestedContainer) Invoke(resolver any) error {
	return c.resolveOnlyContainer().Call(resolver)
}

// Registers a constructed instance of the specified type
// Panics if the registration fails
func RegisterInstance[F any](c *NestedContainer, instance F) {
	c.MustRegisterSingleton(func() F {
		return instance
	})
}

// Registers a named constructed instance of the specified type
// Panics if the registration fails
func RegisterNamedInstance[F any](c *NestedContainer, name string, instance F) {
	c.MustRegisterNamedSingleton(name, func() F {
		return instance
	})
}

// NewScope creates a child that shares ordinary singletons with its parent.
// Scoped registrations get a fresh singleton in the child and remain scoped for descendants.
func (c *NestedContainer) NewScope() (*NestedContainer, error) {
	parentBindings, scopedBindings := c.scopeSnapshot()
	return replayScopedBindings(newNestedContainer(parentBindings), scopedBindings)
}

// NewScopeRegistrationsOnly creates a child without sharing cached singleton instances.
// Scoped registrations remain scoped for descendants.
func (c *NestedContainer) NewScopeRegistrationsOnly() (*NestedContainer, error) {
	parentBindings, scopedBindings := c.scopeSnapshot()
	return replayScopedBindings(newRegistrationsOnly(parentBindings), scopedBindings)
}

func replayScopedBindings(childContainer *NestedContainer, scopedBindings []*binding) (*NestedContainer, error) {
	for _, binding := range scopedBindings {
		if binding.name == "" {
			if err := childContainer.RegisterScoped(binding.resolver); err != nil {
				return nil, err
			}
		} else {
			if err := childContainer.RegisterNamedScoped(binding.name, binding.resolver); err != nil {
				return nil, err
			}
		}
	}

	return childContainer, nil
}

// scopeSnapshot captures the registration map and the scoped bindings to replay from the same state.
func (c *NestedContainer) scopeSnapshot() (container.Container, []*binding) {
	c.bindingsMu.RLock()
	defer c.bindingsMu.RUnlock()

	return c.inner, slices.Clone(c.scopedBindings)
}

// Inspects the specified error to determine whether the error is a
// developer container registration error or an error that was
// returned while instantiating a dependency.
func inspectResolveError(err error) error {
	// Unwrap the current error
	if unwrapped := errors.Unwrap(err); unwrapped != nil {
		err = unwrapped
	}

	// If the unwrapped error is still a container error then return ErrResolveInstance
	if containerErrorRegex.Match([]byte(err.Error())) {
		return fmt.Errorf("%w: %w", ErrResolveInstance, err)
	}

	return err
}
