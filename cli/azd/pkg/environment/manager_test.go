// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package environment

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/azure/azure-dev/cli/azd/pkg/account"
	"github.com/azure/azure-dev/cli/azd/pkg/auth"
	"github.com/azure/azure-dev/cli/azd/pkg/azsdk/storage"
	"github.com/azure/azure-dev/cli/azd/pkg/cloud"
	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/contracts"
	"github.com/azure/azure-dev/cli/azd/pkg/environment/azdcontext"
	"github.com/azure/azure-dev/cli/azd/pkg/input"
	"github.com/azure/azure-dev/cli/azd/pkg/state"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/azure/azure-dev/cli/azd/test/ostest"
	"github.com/joho/godotenv"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	emptyEnvList []*contracts.EnvListEnvironment = []*contracts.EnvListEnvironment{}
	localEnvList []*contracts.EnvListEnvironment = []*contracts.EnvListEnvironment{
		{
			Name:       "env1",
			IsDefault:  true,
			DotEnvPath: ".azure/env1/.env",
		},
		{
			Name:       "env2",
			IsDefault:  false,
			DotEnvPath: ".azure/env2/.env",
		},
	}
	remoteEnvList []*contracts.EnvListEnvironment = []*contracts.EnvListEnvironment{
		{
			Name:      "env1",
			IsDefault: false,
		},
		{
			Name:      "env2",
			IsDefault: false,
		},
		{
			Name:      "env3",
			IsDefault: false,
		},
	}

	getEnv *Environment = NewWithValues("env1", map[string]string{
		"key1":            "value1",
		EnvNameEnvVarName: "env1",
	})
)

func newManagerForTest(
	azdContext *azdcontext.AzdContext,
	console input.Console,
	localDataStore LocalDataStore,
	remoteDataStore RemoteDataStore,
) Manager {
	return &manager{
		azdContext: azdContext,
		console:    console,
		local:      localDataStore,
		remote:     remoteDataStore,
		envCache:   make(map[string]*Environment),
	}
}

func Test_EnvManager_PromptEnvironmentName(t *testing.T) {
	t.Run("valid name", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "would you like to create it?")
		}).Respond(true)

		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "Would you like to set the new environment")
		}).Respond(true)

		mockContext.Console.WhenPrompt(func(options input.ConsoleOptions) bool {
			return true
		}).SetError(errors.New("prompt should not be called for valid environment name"))

		expected := "hello"
		envManager := createEnvManagerForManagerTest(t, mockContext)
		env, err := envManager.LoadOrInitInteractive(*mockContext.Context, expected)
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, expected, env.Name())
	})

	t.Run("empty name gets prompted", func(t *testing.T) {
		expected := "someEnv"

		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.WhenSelect(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "Select an environment to use")
		}).RespondFn(func(options input.ConsoleOptions) (any, error) {
			return 0, nil // Create an environment
		})

		mockContext.Console.WhenPrompt(func(options input.ConsoleOptions) bool {
			return true
		}).Respond(expected)

		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "Would you like to set the new environment")
		}).Respond(true)

		envManager := createEnvManagerForManagerTest(t, mockContext)
		env, err := envManager.LoadOrInitInteractive(*mockContext.Context, "")

		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, expected, env.Name())
	})
}

func createEnvManagerForManagerTest(t *testing.T, mockContext *mocks.MockContext) Manager {
	azdCtx := azdcontext.NewAzdContextWithDirectory(t.TempDir())
	localDataStore := NewLocalFileDataStore(azdCtx, config.NewFileConfigManager(config.NewManager()))

	return newManagerForTest(azdCtx, mockContext.Console, localDataStore, nil)
}

func Test_EnvManager_CreateAndInitEnvironment(t *testing.T) {
	t.Run("invalid name", func(t *testing.T) {
		invalidEnvName := "*!33"

		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "would you like to create it?")
		}).Respond(true)

		envManager := createEnvManagerForManagerTest(t, mockContext)
		env, err := envManager.LoadOrInitInteractive(*mockContext.Context, invalidEnvName)
		require.Error(t, err)
		require.Nil(t, env)
		require.ErrorContains(t, err, fmt.Sprintf("environment name %q is invalid", invalidEnvName))
	})
}

func Test_EnvManager_RejectsInvalidNamesBeforeDataStoreAccess(t *testing.T) {
	for _, name := range []string{"..", ".", "../../trusted-project/.azure/prod", `..\prod`} {
		t.Run(name, func(t *testing.T) {
			for _, operation := range []string{"Get", "LoadOrInit", "Save", "Reload", "Delete"} {
				t.Run(operation, func(t *testing.T) {
					local := &MockDataStore{}
					remote := &MockDataStore{}
					// No console or datastore calls should be needed to reject the name.
					manager := newManagerForTest(nil, nil, local, remote)
					var err error
					switch operation {
					case "Get":
						_, err = manager.Get(t.Context(), name)
					case "LoadOrInit":
						_, err = manager.LoadOrInitInteractive(t.Context(), name)
					case "Save":
						err = manager.Save(t.Context(), New(name))
					case "Reload":
						err = manager.Reload(t.Context(), New(name))
					case "Delete":
						err = manager.Delete(t.Context(), name)
					}
					require.ErrorContains(t, err, "is invalid")
					require.Empty(t, local.Calls)
					require.Empty(t, remote.Calls)
				})
			}
		})
	}
}

func Test_EnvManager_RejectsInvalidDefaultBeforeDataStoreAccess(t *testing.T) {
	azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
	require.NoError(t, os.MkdirAll(azdContext.EnvironmentDirectory(), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(azdContext.EnvironmentDirectory(), ConfigFileName),
		[]byte(`{"defaultEnvironment":"../../trusted-project/.azure/prod"}`), 0600))
	local := &MockDataStore{}
	remote := &MockDataStore{}
	manager := newManagerForTest(azdContext, nil, local, remote)

	env, err := manager.LoadOrInitInteractive(t.Context(), "")
	require.ErrorContains(t, err, "is invalid")
	require.Nil(t, env)
	envs, err := manager.List(t.Context())
	require.ErrorContains(t, err, "is invalid")
	require.Nil(t, envs)
	require.Empty(t, local.Calls)
	require.Empty(t, remote.Calls)
}

func Test_EnvManager_ListWithoutProject(t *testing.T) {
	local := &MockDataStore{}
	remote := &MockDataStore{}
	manager := newManagerForTest(nil, nil, local, remote)

	envs, err := manager.List(t.Context())

	require.ErrorIs(t, err, azdcontext.ErrNoProject)
	require.Nil(t, envs)
	require.Empty(t, local.Calls)
	require.Empty(t, remote.Calls)
}

func Test_EnvManager_List(t *testing.T) {
	mockContext := mocks.NewMockContext(t.Context())
	azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())

	t.Run("LocalOnly", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("List", *mockContext.Context).Return(localEnvList, nil)
		remoteDataStore.On("List", *mockContext.Context).Return(emptyEnvList, nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		envList, err := manager.List(*mockContext.Context)
		require.NoError(t, err)
		require.NotNil(t, envList)

		require.Equal(t, 2, len(envList))
		require.Equal(t, "env1", envList[0].Name)
		require.Equal(t, true, envList[0].HasLocal)
		require.Equal(t, false, envList[0].HasRemote)
		require.Equal(t, ".azure/env1/.env", envList[0].DotEnvPath)
	})

	t.Run("RemoteOnly", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("List", *mockContext.Context).Return(emptyEnvList, nil)
		remoteDataStore.On("List", *mockContext.Context).Return(remoteEnvList, nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		envList, err := manager.List(*mockContext.Context)
		require.NoError(t, err)
		require.NotNil(t, envList)

		require.Equal(t, 3, len(envList))
		require.Equal(t, "env1", envList[0].Name)
		require.Equal(t, false, envList[0].HasLocal)
		require.Equal(t, true, envList[0].HasRemote)
		require.Equal(t, "", envList[0].DotEnvPath)
	})

	t.Run("LocalAndRemote", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("List", *mockContext.Context).Return(localEnvList, nil)
		remoteDataStore.On("List", *mockContext.Context).Return(remoteEnvList, nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		envList, err := manager.List(*mockContext.Context)
		require.NoError(t, err)
		require.NotNil(t, envList)

		require.Equal(t, 3, len(envList))
		require.Equal(t, "env1", envList[0].Name)
		require.Equal(t, true, envList[0].HasLocal)
		require.Equal(t, true, envList[0].HasRemote)
		require.Equal(t, ".azure/env1/.env", envList[0].DotEnvPath)
	})
}

func Test_EnvManager_ListSkipsInvalidLocalRemoteDestination(t *testing.T) {
	for _, entry := range []string{"root-link", ".env", "config.json", ".env.lock", ".state.json", "cache-link"} {
		t.Run(entry, func(t *testing.T) {
			ctx := azdcontext.NewAzdContextWithDirectory(t.TempDir())
			root := filepath.Join(ctx.EnvironmentDirectory(), "prod")
			require.NoError(t, os.MkdirAll(ctx.EnvironmentDirectory(), 0700))
			if entry == "root-link" {
				ostest.DirectoryLink(t, t.TempDir(), root)
			} else if entry == "cache-link" {
				require.NoError(t, os.MkdirAll(root, 0700))
				ostest.DirectoryLink(t, t.TempDir(), filepath.Join(root, state.StateCacheFileName))
			} else {
				require.NoError(t, os.MkdirAll(filepath.Join(root, entry), 0700))
			}
			local := NewLocalFileDataStore(ctx, config.NewFileConfigManager(config.NewManager()))
			require.NoError(t, local.Save(t.Context(), New("valid"), nil))
			remote := &MockDataStore{}
			remote.On("List", t.Context()).Return([]*contracts.EnvListEnvironment{
				{Name: "prod"}, {Name: "valid"}, {Name: "new"},
			}, nil).Once()
			manager := newManagerForTest(ctx, nil, local, remote)

			envs, err := manager.List(t.Context())
			require.NoError(t, err)
			require.Len(t, envs, 2)
			require.Equal(t, "new", envs[0].Name)
			require.True(t, envs[0].HasRemote)
			require.False(t, envs[0].HasLocal)
			require.Equal(t, "valid", envs[1].Name)
			require.True(t, envs[1].HasRemote)
			require.True(t, envs[1].HasLocal)
			remote.AssertExpectations(t)
		})
	}
}

func Test_EnvManager_ListSkipsInvalidDataStoreNames(t *testing.T) {
	invalidNames := []string{
		"", ".", "..", "...", "invalid name", "a/b", `a\b`, strings.Repeat("a", 65), "bad\nname", "bad\x1b[31mname",
	}
	if runtime.GOOS == "windows" {
		invalidNames = append(invalidNames, "prod.", "NUL")
	}
	invalidEnvs := make([]*contracts.EnvListEnvironment, 0, len(invalidNames))
	for _, name := range invalidNames {
		invalidEnvs = append(invalidEnvs, &contracts.EnvListEnvironment{Name: name})
	}

	for _, tt := range []struct {
		name     string
		local    []*contracts.EnvListEnvironment
		remote   []*contracts.EnvListEnvironment
		expected []*Description
	}{
		{
			name:     "AllInvalid",
			local:    emptyEnvList,
			remote:   invalidEnvs,
			expected: []*Description{},
		},
		{
			name:     "AllInvalidLocal",
			local:    invalidEnvs,
			remote:   emptyEnvList,
			expected: []*Description{},
		},
		{
			name:   "MixedLocal",
			local:  append(append([]*contracts.EnvListEnvironment{}, localEnvList...), invalidEnvs...),
			remote: emptyEnvList,
			expected: []*Description{
				{Name: "env1", HasLocal: true, DotEnvPath: ".azure/env1/.env"},
				{Name: "env2", HasLocal: true, DotEnvPath: ".azure/env2/.env"},
			},
		},
		{
			name:  "MixedLocalAndRemote",
			local: localEnvList,
			remote: append([]*contracts.EnvListEnvironment{
				{Name: "env3"},
				{Name: "env1"},
			}, invalidEnvs...),
			expected: []*Description{
				{Name: "env1", HasLocal: true, HasRemote: true, DotEnvPath: ".azure/env1/.env"},
				{Name: "env2", HasLocal: true, DotEnvPath: ".azure/env2/.env"},
				{Name: "env3", HasRemote: true},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
			local := &MockDataStore{}
			remote := &MockDataStore{}
			local.On("List", t.Context()).Return(tt.local, nil).Once()
			remote.On("List", t.Context()).Return(tt.remote, nil).Once()
			manager := newManagerForTest(azdContext, nil, local, remote)

			envs, err := manager.List(t.Context())

			require.NoError(t, err)
			require.Equal(t, tt.expected, envs)
			local.AssertExpectations(t)
			remote.AssertExpectations(t)
		})
	}
}

func Test_EnvManager_GetPreservesLocalReadErrors(t *testing.T) {
	for _, localErr := range []error{
		errors.New("malformed local configuration"),
		os.ErrPermission,
		azdcontext.ErrUnsafeEnvironmentPath,
	} {
		t.Run(localErr.Error(), func(t *testing.T) {
			local := &MockDataStore{}
			remote := &MockDataStore{}
			local.On("Get", t.Context(), "prod").Return(nil, localErr).Once()
			manager := newManagerForTest(nil, nil, local, remote)

			env, err := manager.Get(t.Context(), "prod")

			require.Same(t, localErr, err)
			require.Nil(t, env)
			require.Empty(t, remote.Calls)
			local.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
			local.AssertExpectations(t)
		})
	}
}

func Test_EnvManager_Get(t *testing.T) {
	mockContext := mocks.NewMockContext(t.Context())
	azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())

	t.Run("ExistsLocally", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("Get", *mockContext.Context, "env1").Return(getEnv, nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		env, err := manager.Get(*mockContext.Context, "env1")
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, getEnv, env)
		require.Equal(t, "env1", env.Name())
		require.Equal(t, "env1", env.Getenv(EnvNameEnvVarName))

		localDataStore.AssertNotCalled(t, "Save")
	})

	t.Run("ExistsRemotely", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("Get", *mockContext.Context, "env1").Return(nil, ErrNotFound)
		remoteDataStore.On("Get", *mockContext.Context, "env1").Return(getEnv, nil)
		localDataStore.On("Save", *mockContext.Context, getEnv, mock.Anything).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		env, err := manager.Get(*mockContext.Context, "env1")
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, getEnv, env)
	})

	t.Run("NotFound", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		localDataStore.On("Get", *mockContext.Context, "env1").Return(nil, ErrNotFound)
		remoteDataStore.On("Get", *mockContext.Context, "env1").Return(nil, ErrNotFound)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		env, err := manager.Get(*mockContext.Context, "env1")
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, env)
	})

	// Validates that environments with missing AZURE_ENV_NAME environment variable
	// are syncronized with the environment name.
	t.Run("MissingEnvVarName", func(t *testing.T) {
		localDataStore := &MockDataStore{}

		foundEnv := NewWithValues("env1", map[string]string{
			"key1": "value1",
		})

		localDataStore.On("Get", *mockContext.Context, "env1").Return(foundEnv, nil)
		localDataStore.On("Save", *mockContext.Context, foundEnv, mock.Anything).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)
		env, err := manager.Get(*mockContext.Context, "env1")
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, getEnv, env)
		require.Equal(t, "env1", env.Name())
		require.Equal(t, "env1", env.Getenv(EnvNameEnvVarName))

		localDataStore.AssertCalled(t, "Save", *mockContext.Context, foundEnv, mock.Anything)
	})
}

func Test_EnvManager_Save(t *testing.T) {
	mockContext := mocks.NewMockContext(t.Context())
	azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())

	t.Run("Success", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		env := NewWithValues("env1", map[string]string{
			"key1": "value1",
		})

		localDataStore.On("Save", *mockContext.Context, env, mock.Anything).Return(nil)
		remoteDataStore.On("Save", *mockContext.Context, env, mock.Anything).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		err := manager.Save(*mockContext.Context, env)
		require.NoError(t, err)

		localDataStore.AssertCalled(t, "Save", *mockContext.Context, env, mock.Anything)
		remoteDataStore.AssertCalled(t, "Save", *mockContext.Context, env, mock.Anything)
	})

	t.Run("Error", func(t *testing.T) {
		localDataStore := &MockDataStore{}
		remoteDataStore := &MockDataStore{}

		env := NewWithValues("env1", map[string]string{
			"key1": "value1",
		})

		localDataStore.On("Save", *mockContext.Context, env, mock.Anything).Return(errors.New("error"))

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, remoteDataStore)
		err := manager.Save(*mockContext.Context, env)
		require.Error(t, err)

		localDataStore.AssertCalled(t, "Save", *mockContext.Context, env, mock.Anything)
		remoteDataStore.AssertNotCalled(t, "Save", *mockContext.Context, env, mock.Anything)
	})
}

func TestEnvManagerSaveSelectedKeys(t *testing.T) {
	t.Parallel()
	mockContext := mocks.NewMockContext(t.Context())
	azdCtx := azdcontext.NewAzdContextWithDirectory(t.TempDir())
	local := NewLocalFileDataStore(azdCtx, config.NewFileConfigManager(config.NewManager()))
	seed := NewWithValues("test", map[string]string{
		"KEY": "remove-me", "KEEP": "original", "DYLD_KEEP": "raw-unrelated",
	})
	require.NoError(t, seed.Config.Set("app.enabled", true))
	require.NoError(t, local.Save(t.Context(), seed, nil))
	env, err := local.Get(t.Context(), "test")
	require.NoError(t, err)
	concurrent, err := local.Get(t.Context(), "test")
	require.NoError(t, err)
	concurrent.DotenvSet("KEEP", "concurrent-value")
	concurrent.DotenvSet("ADDED", "concurrent-addition")
	require.NoError(t, concurrent.Config.Set("app.enabled", false))
	require.NoError(t, local.Save(t.Context(), concurrent, nil))
	env.DotenvDelete("KEY")
	env.DotenvSet("PENDING", "pending")
	env.DotenvSet("DYLD_PENDING", "raw-pending")
	require.NoError(t, env.Config.Set("app.pending", true))
	options := &SaveOptions{DotenvKeys: []string{"KEY"}}
	remote := &MockDataStore{}
	remote.On("Save", t.Context(), mock.MatchedBy(func(saved *Environment) bool {
		return saved != env
	}), options).Run(func(args mock.Arguments) {
		saved, ok := args.Get(1).(*Environment)
		require.True(t, ok)
		require.NotNil(t, saved)
		marshalled, err := marshallDotEnv(saved)
		require.NoError(t, err)
		values, err := godotenv.Unmarshal(marshalled)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"KEEP": "concurrent-value", "ADDED": "concurrent-addition", "DYLD_KEEP": "raw-unrelated",
		}, values)
		require.Equal(t, map[string]any{"app": map[string]any{"enabled": false}}, saved.Config.Raw())
	}).Return(nil).Once()

	manager := newManagerForTest(azdCtx, mockContext.Console, local, remote)
	require.NoError(t, manager.SaveWithOptions(t.Context(), env, options))
	require.Equal(t, "pending", env.Getenv("PENDING"))
	value, exists := env.LookupDotenv("DYLD_PENDING")
	require.True(t, exists)
	require.Equal(t, "raw-pending", value)
	require.Equal(t, map[string]any{"app": map[string]any{"enabled": true, "pending": true}}, env.Config.Raw())
	remote.AssertExpectations(t)
}

func TestEnvManagerSaveSelectedKeysRemoteErrors(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"LocalRead", "RemoteSave"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			mockContext := mocks.NewMockContext(t.Context())
			azdCtx := azdcontext.NewAzdContextWithDirectory(t.TempDir())
			local := &MockDataStore{}
			remote := &MockDataStore{}
			env := New("test")
			env.DotenvSet("PENDING", "pending")
			env.DotenvDelete("KEY")
			saved := New("test")
			options := &SaveOptions{DotenvKeys: []string{"KEY"}}
			saveErr := errors.New("save failed")
			local.On("Save", t.Context(), env, options).Return(nil).Once()
			errorText := "saving remote environment"
			if stage == "LocalRead" {
				local.On("Get", t.Context(), "test").Return(nil, saveErr).Once()
				errorText = "loading saved local environment for remote persistence"
			} else {
				local.On("Get", t.Context(), "test").Return(saved, nil).Once()
				remote.On("Save", t.Context(), saved, options).Return(saveErr).Once()
			}

			manager := newManagerForTest(azdCtx, mockContext.Console, local, remote)
			err := manager.SaveWithOptions(t.Context(), env, options)
			require.ErrorIs(t, err, saveErr)
			require.ErrorContains(t, err, errorText)
			require.Equal(t, "pending", env.Getenv("PENDING"))
			local.AssertExpectations(t)
			remote.AssertExpectations(t)
			if stage == "LocalRead" {
				remote.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

func Test_EnvManager_CreateFromContainer(t *testing.T) {
	t.Run("WithRemoteConfig", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		registerContainerComponents(t, mockContext)

		mockContext.Container.MustRegisterSingleton(func() *state.RemoteConfig {
			return &state.RemoteConfig{
				Backend: string(RemoteKindAzureBlobStorage),
				Config:  map[string]any{},
			}
		})

		var envManager Manager
		err := mockContext.Container.Resolve(&envManager)
		require.NoError(t, err)

		manager := envManager.(*manager)
		require.NotNil(t, manager.local)
		require.NotNil(t, manager.remote)
		require.IsType(t, new(StorageBlobDataStore), manager.remote)
	})

	t.Run("WithoutRemoteConfig", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		registerContainerComponents(t, mockContext)

		mockContext.Container.MustRegisterSingleton(func() *state.RemoteConfig {
			return nil
		})

		var envManager Manager
		err := mockContext.Container.Resolve(&envManager)
		require.NoError(t, err)

		manager := envManager.(*manager)
		require.NotNil(t, manager.local)
		require.Nil(t, manager.remote)
	})
}

func registerContainerComponents(t *testing.T, mockContext *mocks.MockContext) {
	mockContext.Container.MustRegisterSingleton(func() context.Context {
		return *mockContext.Context
	})
	mockContext.Container.MustRegisterSingleton(func() auth.MultiTenantCredentialProvider {
		return mockContext.MultiTenantCredentialProvider
	})

	mockContext.Container.MustRegisterSingleton(NewManager)
	mockContext.Container.MustRegisterSingleton(NewLocalFileDataStore)
	mockContext.Container.MustRegisterNamedSingleton(string(RemoteKindAzureBlobStorage), NewStorageBlobDataStore)

	mockContext.Container.MustRegisterSingleton(func() *azcore.ClientOptions {
		return mockContext.CoreClientOptions
	})

	// Register a mock subscription resolver for tests.
	mockContext.Container.MustRegisterSingleton(func() account.SubscriptionResolver {
		return &mockSubscriptionResolver{}
	})

	mockContext.Container.MustRegisterSingleton(func() config.UserConfigManager {
		fileConfigManager := config.NewFileConfigManager(config.NewManager())
		return config.NewUserConfigManager(fileConfigManager)
	})

	mockContext.Container.MustRegisterSingleton(storage.NewBlobSdkClient)
	mockContext.Container.MustRegisterSingleton(config.NewManager)
	mockContext.Container.MustRegisterSingleton(storage.NewBlobClient)

	azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
	mockContext.Container.MustRegisterSingleton(func() *azdcontext.AzdContext {
		return azdContext
	})
	mockContext.Container.MustRegisterSingleton(func() auth.HttpClient {
		return mockContext.HttpClient
	})

	storageAccountConfig := &storage.AccountConfig{
		AccountName:   "test",
		ContainerName: "test",
	}
	mockContext.Container.MustRegisterSingleton(func() *storage.AccountConfig {
		return storageAccountConfig
	})

	mockContext.Container.MustRegisterSingleton(func() *cloud.Cloud {
		return cloud.AzurePublic()
	})
}

// mockSubscriptionResolver is a simple mock for testing.
type mockSubscriptionResolver struct{}

var _ account.SubscriptionResolver = (*mockSubscriptionResolver)(nil)

func (m *mockSubscriptionResolver) GetSubscription(
	ctx context.Context, subscriptionId string,
) (*account.Subscription, error) {
	return &account.Subscription{
		Id:                 subscriptionId,
		TenantId:           "",
		UserAccessTenantId: "",
	}, nil
}

type MockDataStore struct {
	mock.Mock
}

func (m *MockDataStore) EnvPath(env *Environment) (string, error) {
	args := m.Called(env)
	return args.String(0), args.Error(1)
}

func (m *MockDataStore) ConfigPath(env *Environment) (string, error) {
	args := m.Called(env)
	return args.String(0), args.Error(1)
}

func (m *MockDataStore) List(ctx context.Context) ([]*contracts.EnvListEnvironment, error) {
	args := m.Called(ctx)
	return args.Get(0).([]*contracts.EnvListEnvironment), args.Error(1)
}

func (m *MockDataStore) Get(ctx context.Context, name string) (*Environment, error) {
	args := m.Called(ctx, name)

	env, ok := args.Get(0).(*Environment)
	if ok {
		return env, args.Error(1)
	}

	return nil, args.Error(1)
}

func (m *MockDataStore) Reload(ctx context.Context, env *Environment) error {
	args := m.Called(ctx, env)
	return args.Error(0)
}

func (m *MockDataStore) Save(ctx context.Context, env *Environment, options *SaveOptions) error {
	args := m.Called(ctx, env, options)
	return args.Error(0)
}

func (m *MockDataStore) Delete(ctx context.Context, name string) error {
	args := m.Called(ctx, name)
	return args.Error(0)
}

func Test_EnvManager_InstanceCaching(t *testing.T) {
	t.Run("Get returns same instance for same name", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env1 := NewWithValues("test-env", map[string]string{
			"key1":            "value1",
			EnvNameEnvVarName: "test-env",
		})

		// First Get should load from data store
		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env1, nil).Once()

		// Subsequent Gets should trigger Reload on the cached instance
		localDataStore.On("Reload", *mockContext.Context, env1).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// First call - loads from data store
		result1, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.NotNil(t, result1)

		// Second call - should return same instance from cache (after reload)
		result2, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.NotNil(t, result2)

		// Verify it's the exact same pointer
		require.Same(t, result1, result2, "Get should return same instance for same environment name")

		// Third call - verify cache still works
		result3, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, result1, result3, "Cache should persist across multiple calls")

		// Verify Reload was called for cached retrievals
		localDataStore.AssertCalled(t, "Reload", *mockContext.Context, env1)
		localDataStore.AssertNumberOfCalls(t, "Get", 1) // Only called once for initial load
	})

	t.Run("Cached instance is reloaded on each Get", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env := NewWithValues("test-env", map[string]string{
			"key1":            "initial-value",
			EnvNameEnvVarName: "test-env",
		})

		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env, nil).Once()

		// Mock Reload to simulate updating the environment with new data
		callCount := 0
		localDataStore.On("Reload", *mockContext.Context, env).Run(func(args mock.Arguments) {
			callCount++
			// Simulate reload updating the environment
			e := args.Get(1).(*Environment)
			e.DotenvSet("key1", fmt.Sprintf("reloaded-value-%d", callCount))
		}).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// First Get
		result1, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Equal(t, "initial-value", result1.Getenv("key1"))

		// Second Get - should reload and get updated value
		result2, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, result1, result2, "Should be same instance")
		require.Equal(t, "reloaded-value-1", result2.Getenv("key1"), "Reload should update values")

		// Third Get - should reload again
		result3, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, result1, result3, "Should be same instance")
		require.Equal(t, "reloaded-value-2", result3.Getenv("key1"), "Reload should update values again")

		localDataStore.AssertNumberOfCalls(t, "Reload", 2)
	})

	t.Run("Reload failure returns error", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env := NewWithValues("test-env", map[string]string{
			"key1":            "value1",
			EnvNameEnvVarName: "test-env",
		})

		// First Get succeeds
		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env, nil).Once()

		// Second Get: Reload fails - should return error
		reloadErr := errors.New("reload failed")
		localDataStore.On("Reload", *mockContext.Context, env).Return(reloadErr).Once()

		// Third Get: Reload succeeds
		localDataStore.On("Reload", *mockContext.Context, env).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// First call - loads and caches env
		result1, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, env, result1)

		// Second call - reload fails, should return the error
		result2, err := manager.Get(*mockContext.Context, "test-env")
		require.Error(t, err)
		require.ErrorIs(t, err, reloadErr)
		require.Nil(t, result2, "Should return nil on reload failure")

		// Third call - reload succeeds, should return cached instance
		result3, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, env, result3, "Should still return cached instance after reload succeeds")

		localDataStore.AssertNumberOfCalls(t, "Get", 1) // Only called once for initial load
		localDataStore.AssertNumberOfCalls(t, "Reload", 2)
	})

	t.Run("Delete removes from cache", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env1 := NewWithValues("test-env", map[string]string{
			"key1":            "value1",
			EnvNameEnvVarName: "test-env",
		})
		env2 := NewWithValues("test-env", map[string]string{
			"key1":            "value2",
			EnvNameEnvVarName: "test-env",
		})

		// First Get loads env1
		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env1, nil).Once()
		localDataStore.On("Reload", *mockContext.Context, env1).Return(nil)

		// Delete succeeds
		localDataStore.On("Delete", *mockContext.Context, "test-env").Return(nil).Once()

		// After delete, Get loads fresh env2
		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env2, nil).Once()
		localDataStore.On("Reload", *mockContext.Context, env2).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// Load and cache env1
		result1, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, env1, result1)

		// Verify it's cached
		result2, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, env1, result2)

		// Delete the environment
		err = manager.Delete(*mockContext.Context, "test-env")
		require.NoError(t, err)

		// Get after delete should load fresh instance
		result3, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, env2, result3, "After delete, should load fresh instance")
		require.NotSame(t, env1, result3, "Should not return cached instance after delete")

		localDataStore.AssertNumberOfCalls(t, "Get", 2) // Initial load and after delete
	})

	t.Run("Different environment names get different instances", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env1 := NewWithValues("env1", map[string]string{
			"key1":            "value1",
			EnvNameEnvVarName: "env1",
		})
		env2 := NewWithValues("env2", map[string]string{
			"key1":            "value2",
			EnvNameEnvVarName: "env2",
		})

		localDataStore.On("Get", *mockContext.Context, "env1").Return(env1, nil)
		localDataStore.On("Get", *mockContext.Context, "env2").Return(env2, nil)
		localDataStore.On("Reload", *mockContext.Context, env1).Return(nil)
		localDataStore.On("Reload", *mockContext.Context, env2).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// Get env1
		result1, err := manager.Get(*mockContext.Context, "env1")
		require.NoError(t, err)
		require.Same(t, env1, result1)

		// Get env2
		result2, err := manager.Get(*mockContext.Context, "env2")
		require.NoError(t, err)
		require.Same(t, env2, result2)

		// Verify they are different instances
		require.NotSame(t, result1, result2, "Different environment names should have different instances")

		// Get env1 again - should return same instance as first call
		result3, err := manager.Get(*mockContext.Context, "env1")
		require.NoError(t, err)
		require.Same(t, result1, result3, "Same environment name should return same cached instance")
	})

	t.Run("Save does not affect cache", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		azdContext := azdcontext.NewAzdContextWithDirectory(t.TempDir())
		localDataStore := &MockDataStore{}

		env := NewWithValues("test-env", map[string]string{
			"key1":            "value1",
			EnvNameEnvVarName: "test-env",
		})

		localDataStore.On("Get", *mockContext.Context, "test-env").Return(env, nil).Once()
		localDataStore.On("Reload", *mockContext.Context, env).Return(nil)
		localDataStore.On("Save", *mockContext.Context, env, mock.Anything).Return(nil)

		manager := newManagerForTest(azdContext, mockContext.Console, localDataStore, nil)

		// Get and cache the environment
		result1, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)

		// Modify and save
		result1.DotenvSet("key2", "value2")
		err = manager.Save(*mockContext.Context, result1)
		require.NoError(t, err)

		// Get again - should return same instance with modifications
		result2, err := manager.Get(*mockContext.Context, "test-env")
		require.NoError(t, err)
		require.Same(t, result1, result2, "Save should not affect cached instance")
		require.Equal(t, "value2", result2.Getenv("key2"), "Modifications should be visible in cached instance")

		localDataStore.AssertNumberOfCalls(t, "Get", 1) // Only initial load, not after Save
	})
}

func Test_EnvManager_Create_NoPrompt_AutoName(t *testing.T) {
	t.Run("generates name from working directory", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.SetNoPromptMode(true)

		// Use a known directory name so we can assert the generated env name
		tmpDir := t.TempDir()
		knownDir := filepath.Join(tmpDir, "my-cool-project")
		require.NoError(t, os.Mkdir(knownDir, 0755))

		azdCtx := azdcontext.NewAzdContextWithDirectory(knownDir)
		localDataStore := NewLocalFileDataStore(azdCtx, config.NewFileConfigManager(config.NewManager()))
		envManager := newManagerForTest(azdCtx, mockContext.Console, localDataStore, nil)

		env, err := envManager.Create(*mockContext.Context, Spec{Name: ""})
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, "my-cool-project", env.Name())
	})

	t.Run("cleans special characters in directory name", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.SetNoPromptMode(true)

		tmpDir := t.TempDir()
		knownDir := filepath.Join(tmpDir, "my cool project!")
		require.NoError(t, os.Mkdir(knownDir, 0755))

		azdCtx := azdcontext.NewAzdContextWithDirectory(knownDir)
		localDataStore := NewLocalFileDataStore(azdCtx, config.NewFileConfigManager(config.NewManager()))
		envManager := newManagerForTest(azdCtx, mockContext.Console, localDataStore, nil)

		env, err := envManager.Create(*mockContext.Context, Spec{Name: ""})
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, "my-cool-project-", env.Name())
	})

	t.Run("truncates long directory names", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.SetNoPromptMode(true)

		tmpDir := t.TempDir()
		longName := strings.Repeat("a", 100)
		knownDir := filepath.Join(tmpDir, longName)
		require.NoError(t, os.Mkdir(knownDir, 0755))

		azdCtx := azdcontext.NewAzdContextWithDirectory(knownDir)
		localDataStore := NewLocalFileDataStore(azdCtx, config.NewFileConfigManager(config.NewManager()))
		envManager := newManagerForTest(azdCtx, mockContext.Console, localDataStore, nil)

		env, err := envManager.Create(*mockContext.Context, Spec{Name: ""})
		require.NoError(t, err)
		require.NotNil(t, env)
		require.LessOrEqual(t, len(env.Name()), EnvironmentNameMaxLength)
		require.Equal(t, strings.Repeat("a", EnvironmentNameMaxLength), env.Name())
	})

	t.Run("uses provided name even in no-prompt mode", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		mockContext.Console.SetNoPromptMode(true)

		envManager := createEnvManagerForManagerTest(t, mockContext)
		env, err := envManager.Create(*mockContext.Context, Spec{Name: "my-explicit-env"})
		require.NoError(t, err)
		require.NotNil(t, env)
		require.Equal(t, "my-explicit-env", env.Name())
	})
}

func Test_EnvManager_AutoNameQuotesDirectory(t *testing.T) {
	for _, name := range []string{"\x1b", strings.Repeat(".", 64) + "\x1b"} {
		t.Run(strconv.Quote(name), func(t *testing.T) {
			mockContext := mocks.NewMockContext(t.Context())
			mockContext.Console.SetNoPromptMode(true)
			ctx := azdcontext.NewAzdContextWithDirectory(filepath.Join(t.TempDir(), name))
			manager := &manager{azdContext: ctx, console: mockContext.Console}

			err := manager.ensureValidEnvironmentName(t.Context(), &Spec{})

			require.ErrorContains(t, err, "directory "+strconv.Quote(name))
			require.NotContains(t, err.Error(), "\x1b")
		})
	}
}

func Test_CleanName_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple name", "my-project", "my-project"},
		{"spaces replaced", "my project", "my-project"},
		{"special chars replaced", "my@project!v2", "my-project-v2"},
		{"dots preserved", "my.project", "my.project"},
		{"underscores preserved", "my_project", "my_project"},
		{"unicode replaced", "projeçt-naïve", "proje-t-na-ve"},
		// Note: parentheses are valid in env names per EnvironmentNameRegexp: [a-zA-Z0-9-\(\)_\.]
		{"parens preserved", "my(project)", "my(project)"},
		{"empty string", "", ""},
		{"all special chars", "@#$", "---"},
		{"long name not truncated by CleanName", strings.Repeat("a", 100), strings.Repeat("a", 100)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CleanName(tt.input)
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_EnvManager_SeedFromProjectDotEnv(t *testing.T) {
	newRealManager := func(
		t *testing.T,
		projectDir string,
		console input.Console,
	) (*azdcontext.AzdContext, Manager) {
		t.Helper()
		azdCtx := azdcontext.NewAzdContextWithDirectory(projectDir)
		localStore := NewLocalFileDataStore(
			azdCtx,
			config.NewFileConfigManager(config.NewManager()),
		)
		return azdCtx, newManagerForTest(azdCtx, console, localStore, nil)
	}

	t.Run("CreateSeedsFirstEnvAndPreservesRootDotEnv", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		rootContent := strings.Join([]string{
			"FOO=from-root",
			"BAR=\"quoted value\"",
			"AZURE_LOCATION=westus2",
			"AZURE_SUBSCRIPTION_ID=sub-from-root",
			"AZURE_ENV_NAME=ignored-name",
			"AZD_ALLOW_NON_EMPTY_FOLDER=true",
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(rootDotEnv, []byte(rootContent), 0600))

		azdCtx, envMgr := newRealManager(t, projectDir, mockContext.Console)

		env, err := envMgr.Create(*mockContext.Context, Spec{
			Name:         "dev",
			Subscription: "sub-from-flag",
			Location:     "eastus2",
		})
		require.NoError(t, err)

		require.Equal(t, "dev", env.Name())
		require.Equal(t, "dev", env.Getenv(EnvNameEnvVarName))
		require.Equal(t, "from-root", env.Getenv("FOO"))
		require.Equal(t, "quoted value", env.Getenv("BAR"))
		require.Equal(t, "sub-from-flag", env.GetSubscriptionId())
		require.Equal(t, "eastus2", env.GetLocation())
		_, hasAllow := env.LookupDotenv(allowNonEmptyEnvVar)
		require.False(t, hasAllow)

		// Verify seeded values were persisted to .azure/dev/.env.
		_, reloadMgr := newRealManager(t, projectDir, mockContext.Console)
		reloaded, err := reloadMgr.Get(*mockContext.Context, "dev")
		require.NoError(t, err)
		require.Equal(t, "from-root", reloaded.Getenv("FOO"))
		require.Equal(t, "quoted value", reloaded.Getenv("BAR"))
		require.Equal(t, "sub-from-flag", reloaded.GetSubscriptionId())
		require.Equal(t, "eastus2", reloaded.GetLocation())
		require.Equal(t, "dev", reloaded.Getenv(EnvNameEnvVarName))
		_, hasAllow = reloaded.LookupDotenv(allowNonEmptyEnvVar)
		require.False(t, hasAllow)

		// Root .env must remain untouched.
		gotRoot, err := os.ReadFile(rootDotEnv)
		require.NoError(t, err)
		require.Equal(t, rootContent, string(gotRoot))

		// Verify notice output and that project dir matches context.
		require.Equal(t, projectDir, azdCtx.ProjectDirectory())
		out := strings.Join(mockContext.Console.Output(), "\n")
		require.Contains(
			t,
			out,
			"Loaded initial environment values from '.env' into environment 'dev'.",
		)
	})

	t.Run("CreateDoesNotSeedWhenEnvAlreadyExists", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		_, envMgr := newRealManager(t, projectDir, mockContext.Console)

		_, err := envMgr.Create(*mockContext.Context, Spec{Name: "first"})
		require.NoError(t, err)

		// Add a root .env after the first environment exists.
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("FOO=should-not-load\n"), 0600))

		second, err := envMgr.Create(*mockContext.Context, Spec{Name: "second"})
		require.NoError(t, err)
		_, hasFoo := second.LookupDotenv("FOO")
		require.False(t, hasFoo)

		out := strings.Join(mockContext.Console.Output(), "\n")
		require.NotContains(t, out, "Loaded initial environment values")
	})

	t.Run("CreateDoesNotSeedWhenRemoteEnvExists", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("FOO=from-root\n"), 0600))

		azdCtx := azdcontext.NewAzdContextWithDirectory(projectDir)
		localStore := NewLocalFileDataStore(
			azdCtx,
			config.NewFileConfigManager(config.NewManager()),
		)
		remoteStore := &MockDataStore{}
		remoteStore.On("Get", *mockContext.Context, "local-new").Return(nil, ErrNotFound).Once()
		remoteStore.On("List", *mockContext.Context).Return(
			[]*contracts.EnvListEnvironment{{Name: "remote-existing"}},
			nil,
		).Once()
		remoteStore.On("Save", *mockContext.Context, mock.Anything, mock.Anything).Return(nil).Once()

		envMgr := newManagerForTest(azdCtx, mockContext.Console, localStore, remoteStore)
		env, err := envMgr.Create(*mockContext.Context, Spec{Name: "local-new"})
		require.NoError(t, err)
		_, hasFoo := env.LookupDotenv("FOO")
		require.False(t, hasFoo)
		remoteStore.AssertExpectations(t)
	})

	t.Run("LoadOrInitInteractiveEmptyNameSeedsFirstEnv", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("API_KEY=secret\n"), 0600))

		mockContext.Console.WhenPrompt(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "environment name")
		}).Respond("dev")

		azdCtx := azdcontext.NewAzdContextWithDirectory(projectDir)
		localStore := NewLocalFileDataStore(
			azdCtx,
			config.NewFileConfigManager(config.NewManager()),
		)
		remoteStore := &MockDataStore{}
		// One List before save (inside loadOrInitEnvironment) and one
		// after save (for default-env selection); no redundant check.
		remoteStore.On("List", *mockContext.Context).Return(emptyEnvList, nil).Once()
		remoteStore.On("Save", *mockContext.Context, mock.Anything, mock.Anything).Return(nil).Once()
		remoteStore.On("List", *mockContext.Context).Return(
			[]*contracts.EnvListEnvironment{{Name: "dev"}},
			nil,
		).Once()

		envMgr := newManagerForTest(azdCtx, mockContext.Console, localStore, remoteStore)
		env, err := envMgr.LoadOrInitInteractive(*mockContext.Context, "")
		require.NoError(t, err)
		require.Equal(t, "dev", env.Name())
		require.Equal(t, "secret", env.Getenv("API_KEY"))

		out := strings.Join(mockContext.Console.Output(), "\n")
		createdIdx := strings.Index(out, "New environment 'dev' created and set as default")
		seededIdx := strings.Index(
			out,
			"Loaded initial environment values from '.env' into environment 'dev'.",
		)
		require.GreaterOrEqual(t, createdIdx, 0)
		require.Greater(t, seededIdx, createdIdx)
		remoteStore.AssertExpectations(t)
	})

	t.Run("LoadOrInitInteractiveExplicitNameSeedsFirstEnv", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("SERVICE_URL=https://example\n"), 0600))

		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "would you like to create it?")
		}).Respond(true)

		_, envMgr := newRealManager(t, projectDir, mockContext.Console)
		env, err := envMgr.LoadOrInitInteractive(*mockContext.Context, "dev")
		require.NoError(t, err)
		require.Equal(t, "https://example", env.Getenv("SERVICE_URL"))

		out := strings.Join(mockContext.Console.Output(), "\n")
		require.Contains(
			t,
			out,
			"Loaded initial environment values from '.env' into environment 'dev'.",
		)
	})

	t.Run("LoadOrInitInteractiveDoesNotSeedWhenEnvExists", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		_, envMgr := newRealManager(t, projectDir, mockContext.Console)

		_, err := envMgr.Create(*mockContext.Context, Spec{Name: "first"})
		require.NoError(t, err)

		// Malformed .env must not be read when a 2nd env is created.
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("BROKEN=\"unterminated\n"), 0600))

		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "would you like to create it?")
		}).Respond(true)
		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "as default environment?")
		}).Respond(false)

		second, err := envMgr.LoadOrInitInteractive(*mockContext.Context, "second")
		require.NoError(t, err)
		require.Equal(t, "second", second.Name())
		out := strings.Join(mockContext.Console.Output(), "\n")
		require.NotContains(t, out, "Loaded initial environment values")
	})

	t.Run("LoadOrInitInteractiveDeclineDoesNotReadDotEnv", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("BROKEN=\"unterminated\n"), 0600))

		mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
			return strings.Contains(options.Message, "would you like to create it?")
		}).Respond(false)

		_, envMgr := newRealManager(t, projectDir, mockContext.Console)
		env, err := envMgr.LoadOrInitInteractive(*mockContext.Context, "dev")
		require.Error(t, err)
		require.Nil(t, env)
		require.ErrorContains(t, err, "environment dev does not exist")
	})

	t.Run("StaleConfigWithZeroEnvsStillSeeds", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		require.NoError(t, os.WriteFile(rootDotEnv, []byte("STALE_TEST=yes\n"), 0600))

		azdCtx, envMgr := newRealManager(t, projectDir, mockContext.Console)
		require.NoError(t, azdCtx.SetProjectState(azdcontext.ProjectState{
			DefaultEnvironment: "ghost",
		}))

		env, err := envMgr.Create(*mockContext.Context, Spec{Name: "dev"})
		require.NoError(t, err)
		require.Equal(t, "yes", env.Getenv("STALE_TEST"))
	})

	t.Run("EmptyCommentOrFilteredOnlyDotEnvPrintsNoNotice", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			content string
		}{
			{"Empty", ""},
			{"CommentOnly", "# just a comment\n\n"},
			{
				"FilteredOnly",
				"AZURE_ENV_NAME=ignored\nAZD_ALLOW_NON_EMPTY_FOLDER=1\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mockContext := mocks.NewMockContext(t.Context())
				projectDir := t.TempDir()
				rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
				require.NoError(t, os.WriteFile(rootDotEnv, []byte(tc.content), 0600))

				_, envMgr := newRealManager(t, projectDir, mockContext.Console)
				env, err := envMgr.Create(*mockContext.Context, Spec{Name: "dev"})
				require.NoError(t, err)
				require.Equal(t, "dev", env.Getenv(EnvNameEnvVarName))
				_, hasAllow := env.LookupDotenv(allowNonEmptyEnvVar)
				require.False(t, hasAllow)

				out := strings.Join(mockContext.Console.Output(), "\n")
				require.NotContains(t, out, "Loaded initial environment values")
			})
		}
	})

	t.Run("UTF8BOMParsesCleanly", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		rootDotEnv := filepath.Join(projectDir, DotEnvFileName)
		bomContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte("FIRST_KEY=hello\n")...)
		require.NoError(t, os.WriteFile(rootDotEnv, bomContent, 0600))

		_, envMgr := newRealManager(t, projectDir, mockContext.Console)
		env, err := envMgr.Create(*mockContext.Context, Spec{Name: "dev"})
		require.NoError(t, err)
		require.Equal(t, "hello", env.Getenv("FIRST_KEY"))
	})

	t.Run("MalformedOrSymlinkDotEnvFailsWithoutPersisting", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			prepare func(t *testing.T, projectDir string)
			errIs   error
		}{
			{
				name: "Malformed",
				prepare: func(t *testing.T, projectDir string) {
					require.NoError(t, os.WriteFile(
						filepath.Join(projectDir, DotEnvFileName),
						[]byte("BROKEN=\"unterminated\n"),
						0600,
					))
				},
			},
			{
				name: "Symlink",
				prepare: func(t *testing.T, projectDir string) {
					target := filepath.Join(t.TempDir(), "outside.env")
					require.NoError(t, os.WriteFile(target, []byte("SECRET=1\n"), 0600))
					ostest.Symlink(t, target, filepath.Join(projectDir, DotEnvFileName))
				},
				errIs: azdcontext.ErrUnsafeEnvironmentPath,
			},
		} {
			for _, method := range []string{"Create", "LoadOrInitInteractive"} {
				t.Run(tc.name+"/"+method, func(t *testing.T) {
					mockContext := mocks.NewMockContext(t.Context())
					projectDir := t.TempDir()
					tc.prepare(t, projectDir)

					azdCtx, envMgr := newRealManager(t, projectDir, mockContext.Console)

					var err error
					if method == "Create" {
						_, err = envMgr.Create(*mockContext.Context, Spec{Name: "dev"})
					} else {
						mockContext.Console.WhenConfirm(func(options input.ConsoleOptions) bool {
							return strings.Contains(options.Message, "would you like to create it?")
						}).Respond(true)
						_, err = envMgr.LoadOrInitInteractive(*mockContext.Context, "dev")
					}

					require.Error(t, err)
					if tc.errIs != nil {
						require.ErrorIs(t, err, tc.errIs)
					}

					// No partial .azure/dev directory may be created.
					require.NoDirExists(t, filepath.Join(azdCtx.EnvironmentDirectory(), "dev"))
					require.NoFileExists(t, filepath.Join(azdCtx.EnvironmentDirectory(), ConfigFileName))
				})
			}
		}
	})

	t.Run("SubdirectoryCWDStillResolvesProjectRootDotEnv", func(t *testing.T) {
		mockContext := mocks.NewMockContext(t.Context())
		projectDir := t.TempDir()
		subDir := filepath.Join(projectDir, "services", "api")
		require.NoError(t, os.MkdirAll(subDir, 0700))

		require.NoError(t, os.WriteFile(
			filepath.Join(projectDir, DotEnvFileName),
			[]byte("ORIGIN=root\n"),
			0600,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(subDir, DotEnvFileName),
			[]byte("ORIGIN=subdir\nSUBDIR_ONLY=1\n"),
			0600,
		))

		t.Chdir(subDir)

		_, envMgr := newRealManager(t, projectDir, mockContext.Console)
		env, err := envMgr.Create(*mockContext.Context, Spec{Name: "dev"})
		require.NoError(t, err)
		require.Equal(t, "root", env.Getenv("ORIGIN"))
		_, hasSubdir := env.LookupDotenv("SUBDIR_ONLY")
		require.False(t, hasSubdir)
	})
}
