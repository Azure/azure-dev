// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package project

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/stretchr/testify/require"

	"github.com/azure/azure-dev/cli/azd/pkg/async"
	"github.com/azure/azure-dev/cli/azd/pkg/azapi"
	"github.com/azure/azure-dev/cli/azd/pkg/azsdk/storage"
	"github.com/azure/azure-dev/cli/azd/pkg/environment"
	"github.com/azure/azure-dev/cli/azd/pkg/errorhandler"
)

type fakeStorageWebsiteClient struct {
	mu       sync.Mutex
	website  storage.StaticWebsiteProperties
	enabled  []string
	existing []string
	// existingDirs are hierarchical namespace directory entries returned by ListBlobs.
	existingDirs []string
	deletedDirs  []string
	uploaded     map[string]string
	deleted      []string
	getErr       error
	// uploadErr fails every upload when set.
	uploadErr error
	// calls records the order of mutating operations.
	calls []string
	// containerErrs are returned by successive EnsureWebContainer calls; later calls succeed.
	containerErrs  []error
	containerCalls int
	// listErrs are returned by successive ListBlobs calls; later calls succeed.
	listErrs  []error
	listCalls int
}

func (f *fakeStorageWebsiteClient) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeStorageWebsiteClient) GetStaticWebsite(context.Context) (*storage.StaticWebsiteProperties, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &f.website, nil
}

func (f *fakeStorageWebsiteClient) EnableStaticWebsite(_ context.Context, index string, errorDoc string) error {
	f.enabled = []string{index, errorDoc}
	f.record("enable")
	return nil
}

func (f *fakeStorageWebsiteClient) EnsureWebContainer(context.Context) error {
	f.containerCalls++
	if len(f.containerErrs) > 0 {
		err := f.containerErrs[0]
		f.containerErrs = f.containerErrs[1:]
		return err
	}
	return nil
}

func (f *fakeStorageWebsiteClient) ListBlobs(context.Context) (*storage.BlobListing, error) {
	f.listCalls++
	if len(f.listErrs) > 0 {
		err := f.listErrs[0]
		f.listErrs = f.listErrs[1:]
		return nil, err
	}
	return &storage.BlobListing{Files: slices.Clone(f.existing), Directories: slices.Clone(f.existingDirs)}, nil
}

func (f *fakeStorageWebsiteClient) DeleteDirectory(_ context.Context, name string) error {
	f.record("delete-dir")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedDirs = append(f.deletedDirs, name)
	return nil
}

func (f *fakeStorageWebsiteClient) UploadFile(_ context.Context, name string, _ string, contentType string) error {
	if f.uploadErr != nil {
		return f.uploadErr
	}
	f.record("upload")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploaded[name] = contentType
	return nil
}

func (f *fakeStorageWebsiteClient) DeleteBlob(_ context.Context, name string) error {
	f.record("delete")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, name)
	return nil
}

func newTestStorageTarget(client *fakeStorageWebsiteClient, kind string) *storageTarget {
	return &storageTarget{
		newWebsiteClient: func(context.Context, string, string) (storageWebsiteClient, error) {
			return client, nil
		},
		getAccount: func(context.Context, *environment.TargetResource) (*storageAccountInfo, error) {
			info := &storageAccountInfo{Kind: kind}
			info.Properties.PrimaryEndpoints.Blob = "https://acct.blob.core.windows.net/"
			info.Properties.PrimaryEndpoints.Web = "https://acct.z13.web.core.windows.net/"
			return info, nil
		},
	}
}

func newTestStorageTargetWithHns(client *fakeStorageWebsiteClient) *storageTarget {
	target := newTestStorageTarget(client, "StorageV2")
	getAccount := target.getAccount
	target.getAccount = func(ctx context.Context, resource *environment.TargetResource) (*storageAccountInfo, error) {
		info, err := getAccount(ctx, resource)
		if err == nil {
			info.Properties.IsHnsEnabled = true
		}
		return info, err
	}
	return target
}

func newTestProgress(t *testing.T) *async.Progress[ServiceProgress] {
	progress := async.NewProgress[ServiceProgress]()
	go func() {
		for range progress.Progress() {
		}
	}()
	t.Cleanup(progress.Done)
	return progress
}

func writeStaticSite(t *testing.T, dir string, files ...string) {
	for _, name := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(name), 0600))
	}
}

func storageDeployContext(t *testing.T, contentDir string) *ServiceContext {
	serviceContext := NewServiceContext()
	require.NoError(t, serviceContext.Package.Add(&Artifact{
		Kind:         ArtifactKindDirectory,
		Location:     contentDir,
		LocationKind: LocationKindLocal,
	}))
	return serviceContext
}

// resolvedTempDir returns a temp dir with symbolic links resolved (for example /var -> /private/var on macOS), since
// Package returns resolved paths.
func resolvedTempDir(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func storageTargetResource() *environment.TargetResource {
	return environment.NewTargetResource("SUB", "RG", "acct", string(azapi.AzureResourceTypeStorageAccount))
}

func TestStorageTargetPackage(t *testing.T) {
	t.Run("UsesFrameworkOutput", func(t *testing.T) {
		root := resolvedTempDir(t)
		dist := filepath.Join(root, "web", "dist")
		writeStaticSite(t, dist, "index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageJavaScript)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = "dist"

		result, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, dist), newTestProgress(t))
		require.NoError(t, err)
		require.Len(t, result.Artifacts, 1)
		require.Equal(t, dist, result.Artifacts[0].Location)
	})

	t.Run("FallsBackToDist", func(t *testing.T) {
		root := resolvedTempDir(t)
		writeStaticSite(t, filepath.Join(root, "web", "public"), "index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = "public"

		result, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, serviceConfig.Path()), newTestProgress(t))
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, "web", "public"), result.Artifacts[0].Location)
	})

	t.Run("RejectsLanguagesThatIgnoreDist", func(t *testing.T) {
		for _, language := range []ServiceLanguageKind{
			ServiceLanguageGo, ServiceLanguageJava, ServiceLanguageDocker,
		} {
			serviceConfig := createTestServiceConfig("web", StorageTarget, language)
			serviceConfig.Project.Path = t.TempDir()
			serviceConfig.OutputPath = "dist"

			_, err := (&storageTarget{}).Package(
				t.Context(), serviceConfig, NewServiceContext(), newTestProgress(t))
			suggestion, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
			require.True(t, ok, "language %s: expected ErrorWithSuggestion, got %v", language, err)
			require.Contains(t, suggestion.Err.Error(), string(language))
		}
	})

	t.Run("RejectsDistSelectingPackageOrSources", func(t *testing.T) {
		root := resolvedTempDir(t)
		service := filepath.Join(root, "web")
		writeStaticSite(t, service, "index.html", ".env")
		publish := filepath.Join(root, "publish")
		writeStaticSite(t, publish, "appsettings.json")

		tests := map[string]struct {
			language ServiceLanguageKind
			dist     string
			artifact string
		}{
			"DotNetDot":     {ServiceLanguageDotNet, ".", publish},
			"JsDot":         {ServiceLanguageJavaScript, "./", service},
			"JsAlias":       {ServiceLanguageJavaScript, "../web", service},
			"PythonParent":  {ServiceLanguagePython, "..", root},
			"TsDotSegments": {ServiceLanguageTypeScript, "src/..", service},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				serviceConfig := createTestServiceConfig("web", StorageTarget, tt.language)
				serviceConfig.Project.Path = root
				serviceConfig.OutputPath = tt.dist

				_, err := (&storageTarget{}).Package(
					t.Context(), serviceConfig, storageDeployContext(t, tt.artifact), newTestProgress(t))
				require.Error(t, err)
				_, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
				require.True(t, ok, "expected ErrorWithSuggestion, got %v", err)
			})
		}
	})

	t.Run("RejectsDistEscapingDotNetPublishOutput", func(t *testing.T) {
		root := resolvedTempDir(t)
		writeStaticSite(t, filepath.Join(root, "web"), "web.csproj")
		// .NET joins `dist` onto a temporary publish folder, so `dist: ..` selects that folder's parent.
		publishParent := resolvedTempDir(t)
		writeStaticSite(t, publishParent, "publish/web.dll", "unrelated.txt")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageDotNet)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = ".."

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, publishParent), newTestProgress(t))
		_, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
	})

	t.Run("RejectsSymbolicLinksBeforeExport", func(t *testing.T) {
		content := resolvedTempDir(t)
		writeStaticSite(t, content, "index.html")
		if err := os.Symlink(filepath.Join(content, "index.html"), filepath.Join(content, "link.html")); err != nil {
			t.Skipf("symbolic links are not supported: %v", err)
		}

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.OutputPath = content

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, content), newTestProgress(t))
		require.ErrorContains(t, err, "symbolic link")
	})

	t.Run("RejectsProjectRoot", func(t *testing.T) {
		root := t.TempDir()
		serviceConfig := createTestServiceConfig(".", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, root), newTestProgress(t))
		_, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
	})

	t.Run("RejectsFolderContainingProjectRoot", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "app")
		writeStaticSite(t, root, "azure.yaml", "web/index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageCustom)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = filepath.Join("..", "..")

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, serviceConfig.Path()), newTestProgress(t))
		_, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
		require.ErrorContains(t, err, "cannot be the project root or contain it")
	})

	t.Run("RequiresDistForBuildLanguages", func(t *testing.T) {
		root := t.TempDir()
		writeStaticSite(t, filepath.Join(root, "web"), "index.html", ".env")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageJavaScript)
		serviceConfig.Project.Path = root

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, serviceConfig.Path()), newTestProgress(t))
		suggestion, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
		require.Contains(t, suggestion.Suggestion, "dist")
	})

	t.Run("RequiresDistForDotNetPublishOutput", func(t *testing.T) {
		root := t.TempDir()
		publish := t.TempDir()
		writeStaticSite(t, publish, "web.dll", "appsettings.json", "wwwroot/index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageDotNet)
		serviceConfig.Project.Path = root

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, publish), newTestProgress(t))
		suggestion, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
		require.Contains(t, suggestion.Suggestion, "wwwroot")
	})

	t.Run("ReturnsResolvedSymlinkedDist", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "build")
		writeStaticSite(t, target, "index.html")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "web"), 0700))
		if err := os.Symlink(target, filepath.Join(root, "web", "dist")); err != nil {
			t.Skipf("symbolic links are not supported: %v", err)
		}

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = "dist"

		result, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, serviceConfig.Path()), newTestProgress(t))
		require.NoError(t, err)
		resolvedTarget, err := filepath.EvalSymlinks(target)
		require.NoError(t, err)
		require.Equal(t, resolvedTarget, result.Artifacts[0].Location)
	})

	t.Run("AllowsServiceFolderWithoutLanguage", func(t *testing.T) {
		root := resolvedTempDir(t)
		writeStaticSite(t, filepath.Join(root, "web"), "index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root

		result, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, storageDeployContext(t, serviceConfig.Path()), newTestProgress(t))
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, "web"), result.Artifacts[0].Location)
	})

	t.Run("MissingFolder", func(t *testing.T) {
		root := t.TempDir()
		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root
		serviceConfig.OutputPath = "missing"

		_, err := (&storageTarget{}).Package(
			t.Context(), serviceConfig, NewServiceContext(), newTestProgress(t))
		require.ErrorContains(t, err, "does not exist")
	})
}

func TestStorageTargetDeploy(t *testing.T) {
	t.Run("EnablesWebsiteUploadsAndRemovesStaleBlobs", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html", "404.html", "assets/app.js", "assets/site.css")

		client := &fakeStorageWebsiteClient{
			existing: []string{"index.html", "old.js", "assets/old.css"},
			uploaded: map[string]string{},
		}
		target := newTestStorageTarget(client, "StorageV2")

		result, err := target.Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)

		require.Equal(t, []string{"index.html", "404.html"}, client.enabled)
		require.Equal(t, map[string]string{
			"index.html":      "text/html; charset=utf-8",
			"404.html":        "text/html; charset=utf-8",
			"assets/app.js":   "text/javascript; charset=utf-8",
			"assets/site.css": "text/css; charset=utf-8",
		}, client.uploaded)
		slices.Sort(client.deleted)
		require.Equal(t, []string{"assets/old.css", "old.js"}, client.deleted)

		endpoint, found := result.Artifacts.FindFirst(WithKind(ArtifactKindEndpoint))
		require.True(t, found)
		require.Equal(t, "https://acct.z13.web.core.windows.net/", endpoint.Location)
	})

	t.Run("EnablesWebsiteAfterContentIsInPlace", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{existing: []string{"private.txt"}, uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Equal(t, []string{"upload", "delete", "enable"}, client.calls)
	})

	t.Run("LeavesWebsiteDisabledWhenUploadFails", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{uploadErr: errors.New("upload failed"), uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.ErrorContains(t, err, "upload failed")
		require.Nil(t, client.enabled)
	})

	t.Run("UsesStorageTargetPackageArtifact", func(t *testing.T) {
		root := t.TempDir()
		content := filepath.Join(root, "web", "dist")
		writeStaticSite(t, content, "index.html")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root

		// The framework artifact comes first; the storage target's validated artifact is appended last.
		serviceContext := storageDeployContext(t, root)
		require.NoError(t, serviceContext.Package.Add(&Artifact{
			Kind:         ArtifactKindDirectory,
			Location:     content,
			LocationKind: LocationKindLocal,
		}))

		client := &fakeStorageWebsiteClient{uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(), serviceConfig, serviceContext, storageTargetResource(), newTestProgress(t))
		require.NoError(t, err)
		require.Equal(t, map[string]string{"index.html": "text/html; charset=utf-8"}, client.uploaded)
	})

	t.Run("RejectsProjectRootFromPackage", func(t *testing.T) {
		root := t.TempDir()
		writeStaticSite(t, root, "azure.yaml", ".azure/dev/.env")

		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageNone)
		serviceConfig.Project.Path = root

		client := &fakeStorageWebsiteClient{uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(), serviceConfig, storageDeployContext(t, root), storageTargetResource(), newTestProgress(t))
		require.ErrorContains(t, err, "cannot be the project root or contain it")
		require.Empty(t, client.uploaded)
	})

	t.Run("RejectsSourceFolderFromPackageForBuildLanguages", func(t *testing.T) {
		root := t.TempDir()
		serviceConfig := createTestServiceConfig("web", StorageTarget, ServiceLanguageJavaScript)
		serviceConfig.Project.Path = root
		writeStaticSite(t, serviceConfig.Path(), "index.html", ".env")

		client := &fakeStorageWebsiteClient{uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			serviceConfig,
			storageDeployContext(t, serviceConfig.Path()),
			storageTargetResource(),
			newTestProgress(t),
		)
		_, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
		require.Empty(t, client.uploaded)
	})

	t.Run("RemovesConflictingEntriesBeforeUploadWithHns", func(t *testing.T) {
		content := t.TempDir()
		// `docs` changes from a file to a folder, and `guide` from a folder to a file.
		writeStaticSite(t, content, "index.html", "docs/index.html", "guide")

		client := &fakeStorageWebsiteClient{
			existing:     []string{"index.html", "docs", "guide/index.html", "guide/a/page.html", "old.js"},
			existingDirs: []string{"assets", "guide", "guide/a"},
			uploaded:     map[string]string{},
		}
		_, err := newTestStorageTargetWithHns(client).Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)

		require.Equal(t, []string{"delete", "delete", "delete", "delete-dir", "delete-dir"}, client.calls[:5])
		require.Equal(t, []string{"guide/a", "guide"}, client.deletedDirs)
		require.Equal(t, "delete", client.calls[len(client.calls)-2], "unrelated stale files are removed last")
		slices.Sort(client.deleted)
		require.Equal(t, []string{"docs", "guide/a/page.html", "guide/index.html", "old.js"}, client.deleted)
		require.Len(t, client.uploaded, 3)
	})

	t.Run("RemovesFolderMarkedBlobsOnFlatNamespace", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{existingDirs: []string{"private"}, uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Equal(t, []string{"private"}, client.deleted)
		require.Empty(t, client.deletedDirs)
	})

	t.Run("KeepsConflictingFilesLiveUntilUploadOnFlatNamespace", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "docs/index.html")

		client := &fakeStorageWebsiteClient{
			existing:  []string{"docs"},
			uploadErr: errors.New("upload failed"),
			uploaded:  map[string]string{},
		}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.ErrorContains(t, err, "upload failed")
		require.Empty(t, client.deleted)
	})

	t.Run("RejectsSymbolicLinks", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")
		if err := os.Symlink(filepath.Join(content, "index.html"), filepath.Join(content, "link.html")); err != nil {
			t.Skipf("symbolic links are not supported: %v", err)
		}

		client := &fakeStorageWebsiteClient{uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		_, isSuggestion := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, isSuggestion, "expected ErrorWithSuggestion, got %v", err)
		require.ErrorContains(t, err, "symbolic link")
		require.Empty(t, client.uploaded)
	})

	t.Run("FollowsSymlinkedContentFolder", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")
		link := filepath.Join(t.TempDir(), "site")
		if err := os.Symlink(content, link); err != nil {
			t.Skipf("symbolic links are not supported: %v", err)
		}

		client := &fakeStorageWebsiteClient{uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, link),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Contains(t, client.uploaded, "index.html")
	})

	t.Run("KeepsExistingWebsiteConfiguration", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{
			website:  storage.StaticWebsiteProperties{Enabled: true, IndexDocument: "home.html"},
			uploaded: map[string]string{},
		}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Nil(t, client.enabled)
		require.Empty(t, client.deleted)
	})

	t.Run("UnsupportedAccountKind", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		_, err := newTestStorageTarget(&fakeStorageWebsiteClient{}, "Storage").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.ErrorContains(t, err, "does not support static website hosting")
	})

	t.Run("AuthorizationFailureSuggestsDataRole", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{
			getErr: &azcore.ResponseError{StatusCode: http.StatusForbidden},
		}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		suggestion, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, ok, "expected ErrorWithSuggestion, got %v", err)
		require.Contains(t, suggestion.Suggestion, "Storage Blob Data Contributor")
	})

	t.Run("RetriesWhileDataRolePropagates", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		pending := &azcore.ResponseError{
			StatusCode: http.StatusForbidden, ErrorCode: string(bloberror.AuthorizationPermissionMismatch),
		}
		client := &fakeStorageWebsiteClient{containerErrs: []error{pending, pending}, uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Equal(t, 3, client.containerCalls)
		require.Contains(t, client.uploaded, "index.html")
	})

	t.Run("RetriesListingWhileDataRolePropagates", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		pending := &azcore.ResponseError{
			StatusCode: http.StatusForbidden, ErrorCode: string(bloberror.AuthorizationPermissionMismatch),
		}
		client := &fakeStorageWebsiteClient{listErrs: []error{pending}, uploaded: map[string]string{}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.NoError(t, err)
		require.Equal(t, 2, client.listCalls)
		require.Contains(t, client.uploaded, "index.html")
	})

	t.Run("StopsRetryingAfterLimit", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		pending := &azcore.ResponseError{
			StatusCode: http.StatusForbidden, ErrorCode: string(bloberror.AuthorizationPermissionMismatch),
		}
		client := &fakeStorageWebsiteClient{
			containerErrs: slices.Repeat([]error{pending}, storagePermissionRetryAttempts+1),
		}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		_, ok := errors.AsType[*errorhandler.ErrorWithSuggestion](err)
		require.True(t, ok, "expected ErrorWithSuggestion, got %v", err)
		require.Equal(t, storagePermissionRetryAttempts, client.containerCalls)
	})

	t.Run("DoesNotRetryNetworkDenial", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		client := &fakeStorageWebsiteClient{containerErrs: []error{&azcore.ResponseError{
			StatusCode: http.StatusForbidden, ErrorCode: string(bloberror.AuthorizationFailure),
		}}}
		_, err := newTestStorageTarget(client, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.Error(t, err)
		require.Equal(t, 1, client.containerCalls)
	})

	t.Run("RetryHonorsCancellation", func(t *testing.T) {
		content := t.TempDir()
		writeStaticSite(t, content, "index.html")

		pending := &azcore.ResponseError{
			StatusCode: http.StatusForbidden, ErrorCode: string(bloberror.AuthorizationPermissionMismatch),
		}
		client := &fakeStorageWebsiteClient{containerErrs: []error{pending}}
		target := newTestStorageTarget(client, "StorageV2")
		target.permissionRetryDelay = time.Hour
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := target.Deploy(
			ctx,
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			storageDeployContext(t, content),
			storageTargetResource(),
			newTestProgress(t),
		)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, client.containerCalls)
	})

	t.Run("WrongResourceType", func(t *testing.T) {
		_, err := newTestStorageTarget(&fakeStorageWebsiteClient{}, "StorageV2").Deploy(
			t.Context(),
			createTestServiceConfig("web", StorageTarget, ServiceLanguageNone),
			NewServiceContext(),
			environment.NewTargetResource("SUB", "RG", "site", string(azapi.AzureResourceTypeWebSite)),
			newTestProgress(t),
		)
		require.ErrorContains(t, err, "does not match expected resource type")
	})
}

func TestStorageAccountResourceId(t *testing.T) {
	resourceId, err := storageAccountResourceId(storageTargetResource())
	require.NoError(t, err)
	require.Equal(t, "/subscriptions/SUB/resourceGroups/RG/providers/Microsoft.Storage/storageAccounts/acct",
		resourceId.String())
}

func TestStaticContentType(t *testing.T) {
	tests := map[string]string{
		"index.html":           "text/html; charset=utf-8",
		"Assets/LOGO.SVG":      "image/svg+xml",
		"favicon.ico":          "image/x-icon",
		"fonts/a.woff2":        "font/woff2",
		"site.webmanifest":     "application/manifest+json",
		"no-extension":         "application/octet-stream",
		"data.unknown-ext-azd": "application/octet-stream",
	}

	for name, expected := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, expected, staticContentType(name))
		})
	}
}
