// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package packaging

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"azurespringboot/internal/springmodel"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func createMavenProject(t *testing.T) (*azdext.ProjectConfig, *azdext.ServiceConfig) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".mvn", "wrapper"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "src"), 0o700))
	for _, path := range []string{
		"pom.xml",
		"mvnw",
		"mvnw.cmd",
		filepath.Join(".mvn", "wrapper", "maven-wrapper.properties"),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte("fixture"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "pom.xml"), []byte(`<project><dependencies><dependency>
<groupId>com.h2database</groupId><artifactId>h2</artifactId><scope>runtime</scope>
</dependency></dependencies></project>`), 0o600))
	service := &azdext.ServiceConfig{Name: "petclinic", Host: springmodel.SpringHost, RelativePath: "."}
	project := &azdext.ProjectConfig{
		Path:     root,
		Services: map[string]*azdext.ServiceConfig{"petclinic": service},
	}
	return project, service
}

func TestServiceConfigurationRejectsUnsupportedTopLevelProperties(t *testing.T) {
	err := ValidateRawServiceConfiguration("petclinic", map[string]any{
		"host":     springmodel.SpringHost,
		"language": "java",
		"alpha":    nil,
		"beta":     map[string]any{},
		"unknown":  true,
	})
	require.ErrorContains(t, err, "alpha, beta, unknown")
	require.NotContains(t, err.Error(), "true")

	config, configErr := structpb.NewStruct(map[string]any{"secret": "do-not-print"})
	require.NoError(t, configErr)
	service := &azdext.ServiceConfig{
		Name:                 "petclinic",
		Config:               config,
		Docker:               &azdext.DockerProjectOptions{},
		AdditionalProperties: config,
	}
	err = ValidateServiceConfiguration(service)
	require.ErrorContains(t, err, "secret")
	require.NotContains(t, err.Error(), "do-not-print")
}

func TestServicePathRejectsTraversal(t *testing.T) {
	project, service := createMavenProject(t)
	service.RelativePath = ".."
	_, err := ServicePath(project, service)
	require.ErrorContains(t, err, "outside the azd project")
}

func TestServicePathSupportsMultiModuleAncestorMavenWrapper(t *testing.T) {
	outer := t.TempDir()
	projectRoot := filepath.Join(outer, "reactor")
	moduleDir := filepath.Join(projectRoot, "petclinic-web")
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".mvn", "wrapper"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(moduleDir, "src"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "mvnw"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "mvnw.cmd"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, ".mvn", "wrapper", "maven-wrapper.properties"), []byte("props"), 0o600,
	))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "pom.xml"), []byte("<project/>"), 0o600))

	service := &azdext.ServiceConfig{Name: "petclinic-web", Host: springmodel.SpringHost, RelativePath: "./petclinic-web"}
	project := &azdext.ProjectConfig{
		Path:     projectRoot,
		Services: map[string]*azdext.ServiceConfig{"petclinic-web": service},
	}
	resolved, err := ServicePath(project, service)
	require.NoError(t, err)
	expectedModule, err := filepath.EvalSymlinks(moduleDir)
	require.NoError(t, err)
	require.Equal(t, expectedModule, resolved)

	// Wrapper outside projectRoot must not satisfy contained lookup.
	require.NoError(t, os.Remove(filepath.Join(projectRoot, "mvnw")))
	require.NoError(t, os.Remove(filepath.Join(projectRoot, "mvnw.cmd")))
	require.NoError(t, os.MkdirAll(filepath.Join(outer, ".mvn", "wrapper"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outer, "mvnw"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outer, "mvnw.cmd"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(outer, ".mvn", "wrapper", "maven-wrapper.properties"), []byte("props"), 0o600,
	))
	_, err = ServicePath(project, service)
	require.ErrorContains(t, err, "missing required Maven project path")
}

func TestFindContainedMavenWrapperRejectsNearerSymlinkAndIncompleteWrapper(t *testing.T) {
	outer := t.TempDir()
	outsideWrapper := filepath.Join(outer, "outside-mvnw")
	require.NoError(t, os.WriteFile(outsideWrapper, []byte("outside"), 0o600))

	projectRoot := filepath.Join(outer, "reactor")
	moduleDir := filepath.Join(projectRoot, "service")
	require.NoError(t, os.MkdirAll(filepath.Join(projectRoot, ".mvn", "wrapper"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(moduleDir, "src"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "mvnw"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "mvnw.cmd"), []byte("wrapper"), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(projectRoot, ".mvn", "wrapper", "maven-wrapper.properties"), []byte("props"), 0o600,
	))

	// A nearer wrapper missing maven-wrapper.properties must fail instead of falling through to ancestor.
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "mvnw"), []byte("nearer"), 0o600))
	err := findContainedMavenWrapperForOS(projectRoot, moduleDir, "service", "linux")
	require.ErrorContains(t, err, "maven-wrapper.properties")
	require.NoError(t, os.Remove(filepath.Join(moduleDir, "mvnw")))

	// A nearer symlinked wrapper must fail closed even when the ancestor has a valid wrapper.
	linkPath := filepath.Join(moduleDir, "mvnw")
	if symErr := os.Symlink(outsideWrapper, linkPath); symErr != nil {
		t.Skipf("symlinks are unavailable: %v", symErr)
	}
	err = findContainedMavenWrapperForOS(projectRoot, moduleDir, "service", "linux")
	require.ErrorContains(t, err, "invalid or outside-project Maven wrapper")
	err = findContainedMavenWrapperForOS(projectRoot, moduleDir, "service", "windows")
	require.ErrorContains(t, err, "invalid or outside-project Maven wrapper")
}

func TestFindContainedMavenWrapperValidatesPlatformSpecificWrapper(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".mvn", "wrapper"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "mvnw"), []byte("unix-wrapper"), 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, ".mvn", "wrapper", "maven-wrapper.properties"), []byte("props"), 0o600,
	))

	require.NoError(t, findContainedMavenWrapperForOS(root, root, "petclinic", "linux"))

	// Missing mvnw.cmd must fail on Windows even when Unix mvnw exists.
	err := findContainedMavenWrapperForOS(root, root, "petclinic", "windows")
	require.ErrorContains(t, err, `missing required Maven project path "mvnw.cmd"`)

	require.NoError(t, os.WriteFile(filepath.Join(root, "mvnw.cmd"), []byte("win-wrapper"), 0o600))
	require.NoError(t, findContainedMavenWrapperForOS(root, root, "petclinic", "windows"))
}

func TestServicePathRejectsLinkedDirectoryOutsideProject(t *testing.T) {
	project, service := createMavenProject(t)
	outside, _ := createMavenProject(t)
	link := filepath.Join(project.Path, "linked")
	if err := os.Symlink(outside.Path, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	service.RelativePath = "linked"

	_, err := ServicePath(project, service)
	require.ErrorContains(t, err, "outside the azd project")
}

func TestPrepareContainerContextStagesMavenJarAndCleansOwnedFiles(t *testing.T) {
	project, service := createMavenProject(t)
	jarContent := mavenJar(t, java17ClassMajorVersion)
	serviceContext := mavenPackageContext(t, jarContent)

	staged, err := PrepareContainerContext(t.Context(), project, service, serviceContext)
	require.NoError(t, err)
	require.FileExists(t, staged.jarPath)
	content, err := os.ReadFile(staged.jarPath)
	require.NoError(t, err)
	require.Equal(t, jarContent, content)
	require.NoError(t, staged.Cleanup())
	require.NoDirExists(t, staged.directory)
	require.NoFileExists(t, filepath.Join(project.Path, "Dockerfile"))
}

func TestPrepareContainerContextSelectsMatchingJavaLTSRuntime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		major     uint16
		wantImage string
	}{
		{name: "java-17", major: java17ClassMajorVersion, wantImage: "FROM mcr.microsoft.com/openjdk/jdk:17-ubuntu"},
		{name: "java-21", major: java21ClassMajorVersion, wantImage: "FROM mcr.microsoft.com/openjdk/jdk:21-ubuntu"},
		{name: "java-25", major: java25ClassMajorVersion, wantImage: "FROM mcr.microsoft.com/openjdk/jdk:25-ubuntu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, service := createMavenProject(t)
			pkgCtx := mavenPackageContext(t, mavenJar(t, tc.major))
			staged, err := PrepareContainerContext(t.Context(), project, service, pkgCtx)
			require.NoError(t, err)
			defer func() { require.NoError(t, staged.Cleanup()) }()
			recipe, err := os.ReadFile(staged.recipePath)
			require.NoError(t, err)
			require.Contains(t, string(recipe), tc.wantImage)
		})
	}
}

func TestPrepareContainerContextRejectsJavaBytecodeNewerThanRuntime(t *testing.T) {
	project, service := createMavenProject(t)
	serviceContext := mavenPackageContext(t, mavenJar(t, 70))

	_, err := PrepareContainerContext(t.Context(), project, service, serviceContext)
	require.ErrorContains(t, err, "requires Java 26")
	require.ErrorContains(t, err, "Java 17, 21, and 25 LTS")
}

func TestPrepareContainerContextAccountsForBundledDependencyBytecode(t *testing.T) {
	t.Run("java-17 app with stored java-21 dependency selects java-21", func(t *testing.T) {
		project, service := createMavenProject(t)
		depJar := nestedDependencyJar(t, map[string]uint16{"com/dep/Service.class": java21ClassMajorVersion})
		jarBytes := mavenJarWithLibs(t, java17ClassMajorVersion, map[string]nestedJarSpec{
			"BOOT-INF/lib/dep-21.jar": {data: depJar, method: zip.Store},
		})
		staged, err := PrepareContainerContext(t.Context(), project, service, mavenPackageContext(t, jarBytes))
		require.NoError(t, err)
		defer func() { require.NoError(t, staged.Cleanup()) }()
		recipe, err := os.ReadFile(staged.recipePath)
		require.NoError(t, err)
		require.Contains(t, string(recipe), "FROM mcr.microsoft.com/openjdk/jdk:21-ubuntu")
	})

	t.Run("java-17 app with deflated java-25 dependency selects java-25", func(t *testing.T) {
		project, service := createMavenProject(t)
		depJar := nestedDependencyJar(t, map[string]uint16{"com/dep/Modern.class": java25ClassMajorVersion})
		jarBytes := mavenJarWithLibs(t, java17ClassMajorVersion, map[string]nestedJarSpec{
			"BOOT-INF/lib/dep-25.jar": {data: depJar, method: zip.Deflate},
		})
		staged, err := PrepareContainerContext(t.Context(), project, service, mavenPackageContext(t, jarBytes))
		require.NoError(t, err)
		defer func() { require.NoError(t, staged.Cleanup()) }()
		recipe, err := os.ReadFile(staged.recipePath)
		require.NoError(t, err)
		require.Contains(t, string(recipe), "FROM mcr.microsoft.com/openjdk/jdk:25-ubuntu")
	})

	t.Run("multi-release dependency META-INF/versions does not bump baseline runtime", func(t *testing.T) {
		project, service := createMavenProject(t)
		depJar := nestedDependencyJar(t, map[string]uint16{
			"com/dep/Base.class":                       java17ClassMajorVersion,
			"META-INF/versions/25/com/dep/Base.class":  java25ClassMajorVersion,
			"META-INF/versions/26/com/dep/Base2.class": 70,
		})
		jarBytes := mavenJarWithLibs(t, java17ClassMajorVersion, map[string]nestedJarSpec{
			"BOOT-INF/lib/multi-release.jar": {data: depJar, method: zip.Store},
		})
		staged, err := PrepareContainerContext(t.Context(), project, service, mavenPackageContext(t, jarBytes))
		require.NoError(t, err)
		defer func() { require.NoError(t, staged.Cleanup()) }()
		recipe, err := os.ReadFile(staged.recipePath)
		require.NoError(t, err)
		require.Contains(t, string(recipe), "FROM mcr.microsoft.com/openjdk/jdk:17-ubuntu")
	})

	t.Run("java-26 dependency fails closed", func(t *testing.T) {
		project, service := createMavenProject(t)
		depJar := nestedDependencyJar(t, map[string]uint16{"com/dep/Future.class": 70})
		jarBytes := mavenJarWithLibs(t, java17ClassMajorVersion, map[string]nestedJarSpec{
			"BOOT-INF/lib/dep-26.jar": {data: depJar, method: zip.Store},
		})
		_, err := PrepareContainerContext(t.Context(), project, service, mavenPackageContext(t, jarBytes))
		require.ErrorContains(t, err, "requires Java 26")
	})
}

func TestPrepareContainerContextRejectsInvalidJar(t *testing.T) {
	project, service := createMavenProject(t)

	_, err := PrepareContainerContext(t.Context(), project, service, mavenPackageContext(t, []byte("not-a-jar")))
	require.ErrorContains(t, err, "not a valid JAR archive")
}

func TestPrepareContainerContextIgnoresAuthoredRecipeAndDockerignore(t *testing.T) {
	project, service := createMavenProject(t)
	recipe := []byte("FROM authored\nRUN exit 1\n")
	require.NoError(t, os.WriteFile(filepath.Join(project.Path, "Dockerfile"), recipe, 0o600))
	require.NoError(t, os.WriteFile(
		filepath.Join(project.Path, ".dockerignore"),
		[]byte("*\n"),
		0o600,
	))

	require.NoError(t, ValidateSpringBuild(project, service))
	staged, err := PrepareContainerContext(
		t.Context(),
		project,
		service,
		mavenPackageContext(t, mavenJar(t, java17ClassMajorVersion)),
	)
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(project.Path, "Dockerfile"))
	require.NoError(t, err)
	require.Equal(t, recipe, content)
	entries, err := os.ReadDir(staged.directory)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.NoError(t, staged.Cleanup())
	require.NoDirExists(t, staged.directory)
}

func TestPrepareContainerContextUsesIsolatedTempDirectory(t *testing.T) {
	project, service := createMavenProject(t)
	stagingDir := filepath.Join(project.Path, ".azd-springboot")
	require.NoError(t, os.Mkdir(stagingDir, 0o700))
	sentinel := filepath.Join(stagingDir, "keep.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("user"), 0o600))

	staged, err := PrepareContainerContext(
		t.Context(),
		project,
		service,
		mavenPackageContext(t, mavenJar(t, java17ClassMajorVersion)),
	)
	require.NoError(t, err)
	require.NotEqual(t, stagingDir, staged.directory)
	require.NoError(t, staged.Cleanup())
	require.FileExists(t, sentinel)
}

func TestPrepareContainerContextIsolatesConcurrentBuilds(t *testing.T) {
	project, service := createMavenProject(t)
	artifact := mavenPackageContext(t, mavenJar(t, java17ClassMajorVersion))
	first, err := PrepareContainerContext(t.Context(), project, service, artifact)
	require.NoError(t, err)
	second, err := PrepareContainerContext(t.Context(), project, service, artifact)
	require.NoError(t, err)
	require.NotEqual(t, first.directory, second.directory)
	require.NoError(t, first.Cleanup())
	require.FileExists(t, second.jarPath)
	require.NoError(t, second.Cleanup())
}

func TestPrepareContainerContextHonorsCancellation(t *testing.T) {
	project, service := createMavenProject(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := PrepareContainerContext(ctx, project, service, mavenPackageContext(t, mavenJar(t, java17ClassMajorVersion)))
	require.ErrorIs(t, err, context.Canceled)
}

func TestCopyJarDoesNotClaimOrOverwriteExistingFile(t *testing.T) {
	root := t.TempDir()
	source, destination := filepath.Join(root, "source"), filepath.Join(root, "destination")
	require.NoError(t, os.WriteFile(source, []byte("source"), 0o600))
	require.NoError(t, os.WriteFile(destination, []byte("preserve"), 0o600))
	err := copyFileWithContext(t.Context(), source, destination)
	require.Error(t, err)
	// #nosec G304 -- destination is created in t.TempDir() immediately above.
	content, err := os.ReadFile(destination)
	require.NoError(t, err)
	require.Equal(t, "preserve", string(content))
}

func TestFindMavenJarRejectsSymlink(t *testing.T) {
	project, service := createMavenProject(t)
	packageDir := t.TempDir()
	target := filepath.Join(packageDir, "target.jar")
	require.NoError(t, os.WriteFile(target, []byte("jar"), 0o600))
	if err := os.Symlink(target, filepath.Join(packageDir, StagedJarName)); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	serviceContext := &azdext.ServiceContext{Package: []*azdext.Artifact{{
		Kind:         azdext.ArtifactKind_ARTIFACT_KIND_DIRECTORY,
		Location:     packageDir,
		LocationKind: azdext.LocationKind_LOCATION_KIND_LOCAL,
		Metadata:     map[string]string{"framework": "maven"},
	}}}

	_, err := PrepareContainerContext(t.Context(), project, service, serviceContext)
	require.ErrorContains(t, err, "regular file")
}

func mavenPackageContext(t *testing.T, content []byte) *azdext.ServiceContext {
	t.Helper()
	packageDir := t.TempDir()
	// #nosec G703 -- fixed staged JAR name under a fresh test-owned temporary directory.
	require.NoError(t, os.WriteFile(filepath.Join(packageDir, StagedJarName), content, 0o600))
	return &azdext.ServiceContext{Package: []*azdext.Artifact{{
		Kind:         azdext.ArtifactKind_ARTIFACT_KIND_DIRECTORY,
		Location:     packageDir,
		LocationKind: azdext.LocationKind_LOCATION_KIND_LOCAL,
		Metadata:     map[string]string{"framework": "maven"},
	}}}
}

func mavenJar(t *testing.T, classMajorVersion uint16) []byte {
	t.Helper()
	return mavenJarWithLibs(t, classMajorVersion, nil)
}

type nestedJarSpec struct {
	data   []byte
	method uint16
}

func nestedDependencyJar(t *testing.T, classes map[string]uint16) []byte {
	t.Helper()
	var content bytes.Buffer
	writer := zip.NewWriter(&content)
	for name, major := range classes {
		classFile, err := writer.Create(name)
		require.NoError(t, err)
		_, err = classFile.Write([]byte{
			0xca, 0xfe, 0xba, 0xbe,
			0x00, 0x00,
			byte(major >> 8), byte(major & 0xff),
		})
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return content.Bytes()
}

func mavenJarWithLibs(t *testing.T, classMajorVersion uint16, libs map[string]nestedJarSpec) []byte {
	t.Helper()
	var content bytes.Buffer
	writer := zip.NewWriter(&content)
	classFile, err := writer.Create("BOOT-INF/classes/com/example/Application.class")
	require.NoError(t, err)
	_, err = classFile.Write([]byte{
		0xca, 0xfe, 0xba, 0xbe,
		0x00, 0x00,
		byte(classMajorVersion >> 8), byte(classMajorVersion & 0xff),
	})
	require.NoError(t, err)
	for name, spec := range libs {
		header := &zip.FileHeader{Name: name, Method: spec.method}
		libEntry, err := writer.CreateHeader(header)
		require.NoError(t, err)
		_, err = libEntry.Write(spec.data)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return content.Bytes()
}
