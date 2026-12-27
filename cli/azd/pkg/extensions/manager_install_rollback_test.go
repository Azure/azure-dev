// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package extensions

import (
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azure/azure-dev/cli/azd/pkg/config"
	"github.com/azure/azure-dev/cli/azd/pkg/lazy"
	"github.com/azure/azure-dev/cli/azd/test/mocks"
	"github.com/stretchr/testify/require"
)

// rollbackTestArtifactBase is the download prefix the rollback tests serve. The file name is unique per
// extension because downloads are staged in the shared temp directory under their base name.
const rollbackTestArtifactBase = "https://aka.ms/azd/extensions/registry/rollback/"

// rollbackArtifacts returns a downloadable artifact for the current OS, named after the extension.
func rollbackArtifacts(id string) map[string]ExtensionArtifact {
	name := "rollback-" + id
	return map[string]ExtensionArtifact{
		runtime.GOOS: {
			URL:                rollbackTestArtifactBase + name,
			AdditionalMetadata: map[string]any{"entryPoint": name},
		},
	}
}

// rollbackExtension builds registry metadata for an extension with a single version.
func rollbackExtension(id, version string, withBinary bool, deps ...string) *ExtensionMetadata {
	v := ExtensionVersion{Version: version}
	if withBinary {
		v.Artifacts = rollbackArtifacts(id)
	}
	for _, dep := range deps {
		v.Dependencies = append(v.Dependencies, ExtensionDependency{Id: dep})
	}
	return &ExtensionMetadata{Id: id, Namespace: id, DisplayName: id, Versions: []ExtensionVersion{v}}
}

// newRollbackManager returns a manager backed by an isolated config directory and a registry that serves
// the given extensions. Downloads of the extensions named in brokenDownloads fail with a 404.
func newRollbackManager(
	t *testing.T, registry []*ExtensionMetadata, brokenDownloads ...string,
) (*Manager, string, *mocks.MockContext) {
	t.Helper()

	configDir := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", configDir)

	mockContext := mocks.NewMockContext(t.Context())
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return request.URL.String() == extensionRegistryUrl
	}).RespondFn(func(request *http.Request) (*http.Response, error) {
		return mocks.CreateHttpResponseWithBody(request, http.StatusOK, Registry{Extensions: registry})
	})
	mockContext.HttpClient.When(func(request *http.Request) bool {
		return strings.HasPrefix(request.URL.String(), rollbackTestArtifactBase)
	}).RespondFn(func(request *http.Request) (*http.Response, error) {
		for _, id := range brokenDownloads {
			if strings.HasSuffix(request.URL.String(), "rollback-"+id) {
				return mocks.CreateEmptyHttpResponse(request, http.StatusNotFound)
			}
		}
		return mocks.CreateHttpResponseWithBody(request, http.StatusOK, []byte("binary"))
	})

	userConfigManager := config.NewUserConfigManager(config.NewFileConfigManager(config.NewManager()))
	sourceManager := NewSourceManager(mockContext.Container, userConfigManager, mockContext.HttpClient)
	runner := lazy.NewLazy(func() (*Runner, error) {
		return NewRunner(mockContext.CommandRunner), nil
	})
	manager, err := NewManager(userConfigManager, sourceManager, runner, mockContext.HttpClient)
	require.NoError(t, err)
	return manager, configDir, mockContext
}

func requireNotInstalled(t *testing.T, manager *Manager, configDir string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, err := manager.GetInstalled(FilterOptions{Id: id})
		require.ErrorIs(t, err, ErrInstalledExtensionNotFound, "%s must not be installed", id)
		require.NoDirExists(t, filepath.Join(configDir, "extensions", id), "%s must not leave files behind", id)
	}
}

func requireInstalled(t *testing.T, manager *Manager, configDir string, id, version string) {
	t.Helper()
	installed, err := manager.GetInstalled(FilterOptions{Id: id})
	require.NoError(t, err, "%s must be installed", id)
	require.Equal(t, version, installed.Version)
}

func requireFilesKept(t *testing.T, configDir, id string) {
	t.Helper()
	require.FileExists(t, filepath.Join(configDir, "extensions", id, "rollback-"+id))
}

func findRollbackExtension(t *testing.T, manager *Manager, ctx *mocks.MockContext, id string) *ExtensionMetadata {
	t.Helper()
	found, err := manager.FindExtensions(*ctx.Context, &FilterOptions{Id: id})
	require.NoError(t, err)
	require.Len(t, found, 1)
	return found[0]
}

func TestInstall_FailedPackInstallRemovesDependenciesInstalledByThisCall(t *testing.T) {
	manager, configDir, mockContext := newRollbackManager(t, []*ExtensionMetadata{
		rollbackExtension("test.pack", "1.0.0", false, "test.first", "test.second", "test.broken"),
		rollbackExtension("test.first", "1.0.0", true),
		rollbackExtension("test.second", "1.0.0", true),
		rollbackExtension("test.broken", "1.0.0", true),
	}, "test.broken")

	pack := findRollbackExtension(t, manager, mockContext, "test.pack")
	_, err := manager.Install(*mockContext.Context, pack, "")

	require.ErrorContains(t, err, "failed to install dependency")
	require.ErrorContains(t, err, "rolled back test.second, test.first")
	requireNotInstalled(t, manager, configDir, "test.pack", "test.first", "test.second", "test.broken")
}

func TestInstall_FailedPackInstallKeepsDependenciesThatWereAlreadyInstalled(t *testing.T) {
	manager, configDir, mockContext := newRollbackManager(t, []*ExtensionMetadata{
		rollbackExtension("test.pack", "1.0.0", false, "test.existing", "test.new", "test.broken"),
		rollbackExtension("test.existing", "1.0.0", true),
		rollbackExtension("test.new", "1.0.0", true),
		rollbackExtension("test.broken", "1.0.0", true),
	}, "test.broken")

	existing := findRollbackExtension(t, manager, mockContext, "test.existing")
	_, err := manager.Install(*mockContext.Context, existing, "")
	require.NoError(t, err)

	pack := findRollbackExtension(t, manager, mockContext, "test.pack")
	_, err = manager.Install(*mockContext.Context, pack, "")

	require.Error(t, err)
	require.ErrorContains(t, err, "rolled back test.new")
	require.NotContains(t, err.Error(), "test.existing")
	requireInstalled(t, manager, configDir, "test.existing", "1.0.0")
	requireFilesKept(t, configDir, "test.existing")
	requireNotInstalled(t, manager, configDir, "test.pack", "test.new", "test.broken")
}

func TestInstall_FailedNestedPackInstallRemovesTheWholeTree(t *testing.T) {
	manager, configDir, mockContext := newRollbackManager(t, []*ExtensionMetadata{
		rollbackExtension("test.outer", "1.0.0", false, "test.inner", "test.broken"),
		rollbackExtension("test.inner", "1.0.0", false, "test.leaf"),
		rollbackExtension("test.leaf", "1.0.0", true),
		rollbackExtension("test.broken", "1.0.0", true),
	}, "test.broken")

	outer := findRollbackExtension(t, manager, mockContext, "test.outer")
	_, err := manager.Install(*mockContext.Context, outer, "")

	require.ErrorContains(t, err, "rolled back test.inner, test.leaf")
	requireNotInstalled(t, manager, configDir, "test.outer", "test.inner", "test.leaf", "test.broken")
}

func TestInstall_FailedInstallRemovesPartiallyCreatedDirectory(t *testing.T) {
	extension := rollbackExtension("test.partial", "1.0.0", true)
	// The entry point does not exist in the downloaded artifact, so the install fails after the files
	// have been copied into the extension directory.
	extension.Versions[0].Artifacts[runtime.GOOS] = ExtensionArtifact{
		URL: rollbackTestArtifactBase + "rollback-test.partial",
	}
	extension.Versions[0].EntryPoint = "missing-entry-point"
	manager, configDir, mockContext := newRollbackManager(t, []*ExtensionMetadata{extension})

	_, err := manager.Install(*mockContext.Context, findRollbackExtension(t, manager, mockContext, "test.partial"), "")

	require.ErrorContains(t, err, "failed to set executable permission")
	requireNotInstalled(t, manager, configDir, "test.partial")
}

// A dependency upgrade that fails is reported for that dependency only. The pack and the dependency keep the
// records and versions they had before, so a failed upgrade does not lose anything the user already had.
func TestFailedDependencyUpgradeKeepsInstalledState(t *testing.T) {
	pack, child := packWithLeaf("1.0.0", "1.0.0", "2.0.0")
	pack.Versions[0].Dependencies[0].Version = ">=2.0.0"
	child.Versions[1].Artifacts = map[string]ExtensionArtifact{"unsupported-platform": {}}
	manager := newInstallTestManager(t, &mockSource{
		name: MainRegistryName, extensions: []*ExtensionMetadata{pack, child},
	})
	require.NoError(t, manager.userConfig.Set(installedConfigKey, map[string]*Extension{
		pack.Id:  installedRecord(pack.Id, "1.0.0", false, child.Id),
		child.Id: installedRecord(child.Id, "1.0.0", true),
	}))

	_, results, err := manager.ReconcileDependencies(t.Context(), pack, DefaultUpgradeOptions(""))
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, UpgradeStatusFailed, results[0].Status)

	requireInstalled(t, manager, "", pack.Id, "1.0.0")
	requireInstalled(t, manager, "", child.Id, "1.0.0")
}
