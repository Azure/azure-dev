// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cli_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	"github.com/azure/azure-dev/cli/azd/pkg/exec"
	"github.com/azure/azure-dev/cli/azd/pkg/project"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/bicep"
	"github.com/azure/azure-dev/cli/azd/pkg/tools/dotnet"
	"github.com/azure/azure-dev/cli/azd/test/azdcli"
	"github.com/azure/azure-dev/cli/azd/test/azurecleanup"
	"github.com/azure/azure-dev/cli/azd/test/mocks/mockinput"
	"github.com/azure/azure-dev/cli/azd/test/recording"
	"github.com/azure/azure-dev/cli/azd/test/snapshot"
	"github.com/bradleyjkemp/cupaloy/v2"
	"github.com/sethvargo/go-retry"
	"github.com/stretchr/testify/require"
)

// The tests in this file is structured in such a way that:
//
// (fast) go test -run ^Test_CLI_Aspire_DetectGen - Detection + generation acceptance tests.
// (slow, > 10 mins) go test -run ^Test_CLI_Aspire_Deploy -timeout 30m - Full deployment acceptance tests.
// (all) go test -run ^Test_CLI_Aspire -timeout 30m - Runs all tests.

// Test_CLI_Aspire_DetectGen tests the detection and generation of an Aspire project.
func Test_CLI_Aspire_DetectGen(t *testing.T) {
	sn := snapshot.NewDefaultConfig().WithOptions(cupaloy.SnapshotFileExtension(""))
	snRoot := filepath.Join("testdata", "snaps", "aspire-full")

	t.Run("NotRestored", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := newTestContext(t)
		defer cancel()

		// The AppHost package sets IsAspireHost, but it is not there before a restore.
		const projectFormat = `<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup>
    <OutputType>Exe</OutputType>
    <TargetFramework>net10.0</TargetFramework>
  </PropertyGroup>
  <ItemGroup>
    <PackageReference Include="%s" Version="13.0.0" />
  </ItemGroup>
</Project>
`
		dotnetCli := dotnet.NewCli(exec.NewCommandRunner(nil))
		for packageID, want := range map[string]bool{
			dotnet.AspireAppHostPackageID: true,
			"Aspire.Hosting":              false,
		} {
			projectPath := filepath.Join(t.TempDir(), "App.csproj")
			err := os.WriteFile(projectPath, fmt.Appendf(nil, projectFormat, packageID), 0600)
			require.NoError(t, err)

			isAppHost, err := dotnetCli.IsAspireHostProject(ctx, projectPath)
			require.NoError(t, err)
			require.Equal(t, want, isAppHost, packageID)
			require.NoDirExists(t, filepath.Join(filepath.Dir(projectPath), "obj"), "the project is not restored")
		}
	})

	t.Run("ManifestGen", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := newTestContext(t)
		defer cancel()

		dir := t.TempDir()
		// avoid symlinked paths as this may result in the final path returned
		// to be a valid, but aliased path to the absolute entries in the test,
		// which fails the test's path equality assertions.
		//
		// This issue occurs on macOS runner where TempDir returned is symlinked to /private/var.
		dir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)

		t.Logf("DIR: %s", dir)

		envName := randomEnvName()
		t.Logf("AZURE_ENV_NAME: %s", envName)

		err = copySample(dir, "aspire-full")
		require.NoError(t, err, "failed expanding sample")

		dotnetCli := dotnet.NewCli(exec.NewCommandRunner(nil))
		appHostProject := filepath.Join(dir, "AspireAzdTests.AppHost")
		manifestPath := filepath.Join(appHostProject, "manifest.json")

		// Retry dotnet run --publisher manifest as it can be flaky on macOS/Linux runners
		err = retry.Do(ctx, retry.WithMaxRetries(3, retry.NewConstant(2*time.Second)), func(ctx context.Context) error {
			if err := dotnetCli.PublishAppHostManifest(ctx, appHostProject, manifestPath, ""); err != nil {
				t.Logf("PublishAppHostManifest failed (will retry): %v", err)
				return retry.RetryableError(err)
			}
			return nil
		})
		require.NoError(t, err)

		manifestFolder := filepath.Dir(manifestPath)
		// Snapshot every json and bicep under manifest path
		err = filepath.WalkDir(manifestFolder, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fileName := d.Name()
			fileExt := filepath.Ext(fileName)
			parentFolder := filepath.Base(filepath.Dir(path))
			manifestFolderName := filepath.Base(manifestFolder)
			if !d.IsDir() && parentFolder == manifestFolderName && (fileExt == ".bicep" || fileName == "manifest.json") {
				return snapshotFile(sn, snRoot, manifestFolder, path)
			}

			return nil
		})
		require.NoError(t, err)
	})

	t.Run("Init", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := newTestContext(t)
		defer cancel()

		dir := tempDirWithDiagnostics(t)

		// create subdirectory with a known name
		dir = filepath.Join(dir, "AspireAzdTests")
		err := os.MkdirAll(dir, 0755)
		require.NoError(t, err, "failed creating temp dir")
		t.Logf("DIR: %s", dir)

		envName := randomEnvName()
		t.Logf("AZURE_ENV_NAME: %s", envName)

		err = copySample(dir, "aspire-full")
		require.NoError(t, err, "failed expanding sample")

		// Rename existing azure.yaml that is included with the sample
		err = os.Rename(filepath.Join(dir, "azure.yaml"), filepath.Join(dir, "azure.yaml.old"))
		require.NoError(t, err, "renaming azure.yaml")

		cli := azdcli.NewCLI(t)
		cli.WorkingDirectory = dir

		initResponses := []string{
			"Scan current directory",                   // Initialize from code
			"Confirm and continue initializing my app", // Confirm everything looks good.
			"n",     // Don't expose 'apiservice' service.
			"y",     // Expose 'webfrontend' service.
			envName, // The name of the environment to create.
			"",      // ensure a trailing newline when we join each of these lines together.
		}
		_, err = cli.RunCommandWithStdIn(ctx, strings.Join(initResponses, "\n"), "init")
		require.NoError(t, err)

		require.FileExists(t, filepath.Join(dir, "azure.yaml"))

		prj, err := project.Load(ctx, filepath.Join(dir, "azure.yaml"))
		require.NoError(t, err)

		old, err := project.Load(ctx, filepath.Join(dir, "azure.yaml.old"))
		require.NoError(t, err)

		// Clean relative paths to account for OS differences
		for svc := range prj.Services {
			prj.Services[svc].RelativePath = filepath.Clean(prj.Services[svc].RelativePath)
		}

		for svc := range old.Services {
			old.Services[svc].RelativePath = filepath.Clean(old.Services[svc].RelativePath)
		}

		require.Equal(t, prj.Services, old.Services)
	})

	t.Run("InfraSynth", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := newTestContext(t)
		defer cancel()

		dir := tempDirWithDiagnostics(t)
		t.Logf("DIR: %s", dir)

		// create subdirectory with a known name
		dir = filepath.Join(dir, "AspireAzdTests")
		err := os.MkdirAll(dir, 0755)
		require.NoError(t, err, "failed creating temp dir")
		t.Logf("DIR: %s", dir)

		envName := randomEnvName()
		t.Logf("AZURE_ENV_NAME: %s", envName)

		err = copySample(dir, "aspire-full")
		require.NoError(t, err, "failed expanding sample")

		cli := azdcli.NewCLI(t)
		cli.WorkingDirectory = dir
		cli.Env = os.Environ()

		_, err = cli.RunCommand(ctx, "infra", "synth")
		require.NoError(t, err)

		bicepCli := bicep.NewCli(mockinput.NewMockConsole(), exec.NewCommandRunner(nil))

		// Validate bicep builds without errors
		// cdk lint errors are expected
		_, err = bicepCli.Build(ctx, filepath.Join(dir, "infra", "main.bicep"))
		require.NoError(t, err)

		// Snapshot everything under infra and manifests
		err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}

			parentDir := filepath.Base(filepath.Dir(path))
			fileExt := filepath.Ext(path)
			if !d.IsDir() && parentDir == "infra" || parentDir == "manifests" || fileExt == ".bicep" {
				return snapshotFile(sn, snRoot, dir, path)
			}

			return nil
		})
		require.NoError(t, err)
	})

	t.Run("InfraGenerate", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := newTestContext(t)
		defer cancel()

		dir := tempDirWithDiagnostics(t)
		t.Logf("DIR: %s", dir)

		// create subdirectory with a known name
		dir = filepath.Join(dir, "AspireAzdTests")
		err := os.MkdirAll(dir, 0755)
		require.NoError(t, err, "failed creating temp dir")
		t.Logf("DIR: %s", dir)

		envName := randomEnvName()
		t.Logf("AZURE_ENV_NAME: %s", envName)

		err = copySample(dir, "aspire-full")
		require.NoError(t, err, "failed expanding sample")

		cli := azdcli.NewCLI(t)
		cli.WorkingDirectory = dir
		cli.Env = os.Environ()

		_, err = cli.RunCommand(ctx, "infra", "generate")
		require.NoError(t, err)

		bicepCli := bicep.NewCli(mockinput.NewMockConsole(), exec.NewCommandRunner(nil))

		// Validate bicep builds without errors
		// cdk lint errors are expected
		_, err = bicepCli.Build(ctx, filepath.Join(dir, "infra", "main.bicep"))
		require.NoError(t, err)

		// Snapshot everything under infra and manifests
		err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}

			parentDir := filepath.Base(filepath.Dir(path))
			fileExt := filepath.Ext(path)
			if !d.IsDir() && parentDir == "infra" || parentDir == "manifests" || fileExt == ".bicep" {
				return snapshotFile(sn, snRoot, dir, path)
			}

			return nil
		})
		require.NoError(t, err)
	})
}

func cleanupDeployments(
	_ context.Context,
	t *testing.T,
	azCLI *azdcli.CLI,
	session *recording.Session,
	envName string,
) {
	if session != nil && session.Playback {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := azurecleanup.CleanupSubscriptionDeployments(
		ctx,
		azdcli.NewTestCredential(azCLI),
		cfg.SubscriptionID,
		envName,
	)
	if err != nil {
		t.Logf("warning: cleanup subscription deployments for environment %q: %v", envName, err)
	}
}

func cleanupRg(ctx context.Context, t *testing.T, azCLI *azdcli.CLI, session *recording.Session, rg string) {
	if session != nil && session.Playback {
		return
	}

	client, err := armresources.NewResourceGroupsClient(cfg.SubscriptionID, azdcli.NewTestCredential(azCLI), nil)
	if err != nil {
		return
	}

	_, err = client.Get(ctx, rg, nil)
	if err != nil {
		t.Logf("cleanupRg: failed to get rg: %v", err)
		return
	}

	// no need to wait for the delete operation to complete
	_, err = client.BeginDelete(ctx, rg, nil)
	if err != nil {
		t.Logf("cleanupRg: failed to delete rg: %v", err)
		return
	}

}

// Snapshots a file located at targetPath. Saves the snapshot to snapshotRoot/rel, where rel is relative to targetRoot.
func snapshotFile(
	sn *cupaloy.Config,
	snapshotRoot string,
	targetRoot string,
	targetPath string) error {
	relDir, err := filepath.Rel(targetRoot, filepath.Dir(targetPath))
	if err != nil {
		return err
	}

	contents, err := os.ReadFile(targetPath)
	if err != nil {
		return err
	}

	// normalize line endings
	contents = []byte(strings.ReplaceAll(string(contents), "\r\n", "\n"))

	err = sn.
		WithOptions(cupaloy.SnapshotSubdirectory(filepath.Join(snapshotRoot, relDir))).
		SnapshotWithName(filepath.Base(targetPath), string(contents))
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Join(relDir, filepath.Base(targetPath)), err)
	}

	return nil
}

type logWriter struct {
	t           *testing.T
	sb          strings.Builder
	prefix      string
	initialTime time.Time
}

func (l *logWriter) Write(bytes []byte) (n int, err error) {
	for i, b := range bytes {
		err = l.sb.WriteByte(b)
		if err != nil {
			return i, err
		}

		if b == '\n' {
			l.t.Logf("%s %s%s", time.Since(l.initialTime).Round(1*time.Millisecond), l.prefix, l.sb.String())
			l.sb.Reset()
		}
	}
	return len(bytes), nil
}
