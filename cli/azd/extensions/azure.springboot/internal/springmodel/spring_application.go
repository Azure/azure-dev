// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Dependencies summarizes the database-related dependencies discovered for a Spring service.
type Dependencies struct {
	Database      bool
	H2            bool
	PostgreSQL    bool
	AzureIdentity bool
	AzureJDBC     bool
}

type springArchive struct {
	reader       *zip.ReadCloser
	resources    map[string]*zip.File
	dependencies Dependencies
}

func openSpringArchive(filename string) (*springArchive, error) {
	info, err := os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() {
		return nil, configurationError("the packaged Spring application must be an existing regular JAR")
	}
	reader, err := zip.OpenReader(filename)
	if err != nil {
		return nil, configurationError("the packaged Spring application is not a readable JAR")
	}
	archive := &springArchive{reader: reader, resources: map[string]*zip.File{}}
	fail := func() (*springArchive, error) {
		return nil, errors.Join(configurationError("the packaged Spring application has invalid or ambiguous resources"),
			reader.Close())
	}
	if len(reader.File) > 50000 {
		return fail()
	}
	for _, file := range reader.File {
		if name, present := strings.CutPrefix(file.Name, "BOOT-INF/classes/"); present {
			if file.FileInfo().IsDir() {
				continue
			}
			if !fs.ValidPath(name) || !file.Mode().IsRegular() || archive.resources[name] != nil {
				return fail()
			}
			archive.resources[name] = file
		}
		if name, present := strings.CutPrefix(file.Name, "BOOT-INF/lib/"); present && strings.HasSuffix(name, ".jar") {
			mergeSpringDependencies(&archive.dependencies, classifyLibraryJarName(name))
		}
	}
	if len(archive.resources) == 0 {
		return fail()
	}
	return archive, nil
}

func (a *springArchive) read(name string) ([]byte, error) {
	file := a.resources[name]
	if file == nil {
		return nil, fs.ErrNotExist
	}
	if file.UncompressedSize64 > 8*1024*1024 {
		return nil, configurationError("a packaged Spring configuration file exceeds the supported size")
	}
	reader, err := file.Open()
	if err != nil {
		return nil, configurationError("a packaged Spring configuration file cannot be opened")
	}
	data, readErr := ReadConfigurationData(reader)
	return data, errors.Join(readErr, reader.Close())
}

func (a *springArchive) directory(name string) bool {
	prefix := strings.TrimSuffix(name, "/") + "/"
	if name == "" || name == "." {
		return true
	}
	for resource := range a.resources {
		if strings.HasPrefix(resource, prefix) {
			return true
		}
	}
	return false
}

// ReadConfigurationData reads a bounded Spring configuration or Bicep parameter document.
func ReadConfigurationData(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, 8*1024*1024+1))
	if err != nil {
		return nil, configurationError("a Spring configuration file cannot be read")
	}
	if len(data) > 8*1024*1024 {
		return nil, configurationError("a Spring configuration file exceeds the supported size")
	}
	return data, nil
}

type mavenPOMDeclaration struct {
	Group    string `xml:"groupId"`
	Artifact string `xml:"artifactId"`
	Parent   struct {
		Group        string  `xml:"groupId"`
		Artifact     string  `xml:"artifactId"`
		RelativePath *string `xml:"relativePath"`
	} `xml:"parent"`
	Dependencies []struct {
		Group    string `xml:"groupId"`
		Artifact string `xml:"artifactId"`
		Scope    string `xml:"scope"`
	} `xml:"dependencies>dependency"`
	Profiles []struct {
		Dependencies []struct {
			Group    string `xml:"groupId"`
			Artifact string `xml:"artifactId"`
			Scope    string `xml:"scope"`
		} `xml:"dependencies>dependency"`
	} `xml:"profiles>profile"`
}

func readMavenPOM(pomPath string) (*mavenPOMDeclaration, error) {
	info, err := os.Lstat(pomPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, configurationError("the application Maven dependency declaration cannot be read")
	}
	file, err := os.Open(pomPath) //nolint:gosec // G304: path is contained and verified by callers
	if err != nil {
		return nil, configurationError("the application Maven dependency declaration cannot be read")
	}
	defer file.Close()
	data, err := ReadConfigurationData(file)
	if err != nil {
		return nil, err
	}
	var pom mavenPOMDeclaration
	if err := xml.Unmarshal(data, &pom); err != nil {
		return nil, configurationError("the application Maven dependency declaration is invalid")
	}
	return &pom, nil
}

// ReadDependenciesInProject inspects a Maven module and its contained parent POM hierarchy.
func ReadDependenciesInProject(
	ctx context.Context, projectRoot, serviceRoot string,
) (Dependencies, error) {
	if err := ctx.Err(); err != nil {
		return Dependencies{}, err
	}

	resolvedProject, err := filepath.Abs(projectRoot)
	if err != nil {
		return Dependencies{}, err
	}
	resolvedProject, err = filepath.EvalSymlinks(resolvedProject)
	if err != nil {
		return Dependencies{}, err
	}

	currentPOM, err := filepath.Abs(filepath.Join(serviceRoot, "pom.xml"))
	if err != nil {
		return Dependencies{}, err
	}
	currentPOM, err = filepath.EvalSymlinks(currentPOM)
	if err != nil {
		return Dependencies{}, configurationError(
			"the application Maven dependency declaration cannot be read",
		)
	}

	var coordinates []string
	visited := map[string]bool{}
	const maxParentDepth = 8
	unresolvedExternalParent := false

	for range maxParentDepth {
		key := strings.ToLower(currentPOM)
		if visited[key] {
			return Dependencies{}, configurationError(
				"the application Maven parent hierarchy contains a cycle",
			)
		}
		visited[key] = true

		pom, err := readMavenPOM(currentPOM)
		if err != nil {
			return Dependencies{}, err
		}
		for _, profile := range pom.Profiles {
			for _, dep := range profile.Dependencies {
				if dep.Scope != "test" {
					return Dependencies{}, configurationError(
						"Maven profile dependencies require packaged JAR evidence",
					)
				}
			}
		}
		for _, dep := range pom.Dependencies {
			if dep.Scope == "test" || dep.Scope == "system" {
				continue
			}
			if dep.Group == "" || dep.Artifact == "" ||
				strings.Contains(dep.Group+dep.Artifact+dep.Scope, "${") {
				return Dependencies{}, configurationError(
					"unresolved Maven runtime dependencies require packaged JAR evidence",
				)
			}
			coordinates = append(coordinates, dep.Group+":"+dep.Artifact)
		}

		if pom.Parent.Artifact == "" ||
			(pom.Parent.Group == "org.springframework.boot" &&
				pom.Parent.Artifact == "spring-boot-starter-parent") {
			unresolvedExternalParent = false
			break
		}

		parentPOM, ok := resolveContainedParentPOM(
			resolvedProject, filepath.Dir(currentPOM), pom.Parent.Group, pom.Parent.Artifact, pom.Parent.RelativePath,
		)
		if !ok {
			unresolvedExternalParent = true
			break
		}
		currentPOM = parentPOM
		unresolvedExternalParent = true
	}

	result := springDependenciesFromCoordinates(coordinates)
	if !result.H2 && !result.PostgreSQL && unresolvedExternalParent {
		return Dependencies{}, configurationError(
			"inherited Maven runtime dependencies require packaged JAR evidence",
		)
	}
	return result, nil
}

func resolveContainedParentPOM(
	projectRoot, currentDir, expectedGroup, expectedArtifact string, rawRelativePath *string,
) (string, bool) {
	relPath := "../pom.xml"
	if rawRelativePath != nil {
		relPath = strings.TrimSpace(*rawRelativePath)
		if relPath == "" {
			return "", false
		}
	}
	if filepath.IsAbs(relPath) || strings.Contains(relPath, ":") {
		return "", false
	}
	candidate := filepath.Join(currentDir, filepath.FromSlash(relPath))
	if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
		candidate = filepath.Join(candidate, "pom.xml")
	}
	if !RegularContainedFile(projectRoot, candidate) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	parentPOM, err := readMavenPOM(resolved)
	if err != nil {
		return "", false
	}
	effectiveGroup := parentPOM.Group
	if effectiveGroup == "" {
		effectiveGroup = parentPOM.Parent.Group
	}
	if parentPOM.Artifact != expectedArtifact || (expectedGroup != "" && effectiveGroup != expectedGroup) {
		return "", false
	}
	return resolved, true
}

func springDependenciesFromCoordinates(coordinates []string) Dependencies {
	var result Dependencies
	for _, coordinate := range coordinates {
		_, artifact, _ := strings.Cut(coordinate, ":")
		result.Database = result.Database || isDatabaseDependency(artifact)
		switch coordinate {
		case "com.h2database:h2":
			result.H2 = true
		case "org.postgresql:postgresql":
			result.PostgreSQL = true
		case "com.azure:azure-identity-extensions":
			result.AzureIdentity = true
		case "com.azure.spring:spring-cloud-azure-starter-jdbc-postgresql":
			result.AzureJDBC, result.AzureIdentity, result.PostgreSQL = true, true, true
		}
	}
	return result
}

func mergeSpringDependencies(target *Dependencies, extra Dependencies) {
	target.Database = target.Database || extra.Database
	target.H2 = target.H2 || extra.H2
	target.PostgreSQL = target.PostgreSQL || extra.PostgreSQL
	target.AzureIdentity = target.AzureIdentity || extra.AzureIdentity
	target.AzureJDBC = target.AzureJDBC || extra.AzureJDBC
}

func classifyLibraryJarName(name string) Dependencies {
	lower := strings.ToLower(name)
	result := Dependencies{Database: isDatabaseDependency(lower)}
	switch {
	case strings.HasPrefix(lower, "h2-") || lower == "h2.jar":
		result.H2, result.Database = true, true
	case strings.HasPrefix(lower, "postgresql-") || lower == "postgresql.jar":
		result.PostgreSQL, result.Database = true, true
	case strings.HasPrefix(lower, "azure-identity-extensions-") || lower == "azure-identity-extensions.jar":
		result.AzureIdentity = true
	case strings.HasPrefix(lower, "spring-cloud-azure-starter-jdbc-postgresql-") ||
		lower == "spring-cloud-azure-starter-jdbc-postgresql.jar":
		result.AzureJDBC, result.Database = true, true
	}
	return result
}

func isDatabaseDependency(artifact string) bool {
	name := strings.ToLower(artifact)
	if strings.HasPrefix(name, "hibernate-validator") {
		return false
	}
	if strings.Contains(name, "jdbc") || strings.Contains(name, "r2dbc") {
		return true
	}
	for _, prefix := range []string{
		"spring-boot-starter-data-", "spring-data-", "hibernate-", "mybatis-", "hikaricp", "commons-dbcp",
		"mysql-connector", "mariadb-java-client", "hsqldb", "derby", "ojdbc", "mongodb-driver",
		"mongo-java-driver", "lettuce-core", "jedis", "neo4j-java-driver", "spring-boot-starter-jooq",
		"jooq", "flyway-", "liquibase-", "c3p0",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func springArchiveResource(location, relative string) (string, error) {
	name, classpath := strings.CutPrefix(location, "classpath:")
	if classpath {
		name = strings.TrimPrefix(name, "/")
	} else if after, ok := strings.CutPrefix(relative, "classpath:/"); ok {
		name = path.Join(path.Dir(after), location)
	} else {
		return "", configurationError("the packaged Spring configuration location cannot be mapped")
	}
	name = path.Clean(name)
	if (name != "." && !fs.ValidPath(name)) || strings.ContainsAny(name, `\:*`) {
		return "", configurationError("a packaged Spring configuration path is unsupported or outside the application")
	}
	if name == "." {
		name = ""
	}
	return "classpath:/" + name, nil
}
