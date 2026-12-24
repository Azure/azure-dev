// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeRepoFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	return root
}

func TestMavenJavaVersionPrecedenceAndNormalization(t *testing.T) {
	tests := []struct {
		name           string
		pomXML         string
		expectedValue  string
		expectedKind   string
		expectedDetail string
	}{
		{
			name: "release beats java.version and target",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<properties>
					<maven.compiler.release>21</maven.compiler.release>
					<java.version>17</java.version>
					<maven.compiler.target>11</maven.compiler.target>
				</properties>
			</project>`,
			expectedValue:  "21",
			expectedKind:   ProvenancePOMProperty,
			expectedDetail: "maven.compiler.release",
		},
		{
			name: "java.version beats target and source",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<properties>
					<java.version>17</java.version>
					<maven.compiler.target>11</maven.compiler.target>
					<maven.compiler.source>11</maven.compiler.source>
				</properties>
			</project>`,
			expectedValue:  "17",
			expectedKind:   ProvenancePOMProperty,
			expectedDetail: "java.version",
		},
		{
			name: "normalizes 1.8 to 8 from compiler plugin",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<build>
					<plugins>
						<plugin>
							<groupId>org.apache.maven.plugins</groupId>
							<artifactId>maven-compiler-plugin</artifactId>
							<configuration>
								<target>1.8</target>
								<source>1.8</source>
							</configuration>
						</plugin>
					</plugins>
				</build>
			</project>`,
			expectedValue:  "8",
			expectedKind:   ProvenancePOMPlugin,
			expectedDetail: "maven-compiler-plugin:target",
		},
		{
			name: "omitted java version remains nil",
			pomXML: `<project>
				<artifactId>app</artifactId>
			</project>`,
			expectedValue: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRepoFiles(t, map[string]string{"pom.xml": tc.pomXML})
			resolvedRoot, err := filepath.EvalSymlinks(root)
			require.NoError(t, err)
			reactor := newMavenReactor(resolvedRoot)
			pom, err := reactor.loadPOM(filepath.Join(resolvedRoot, "pom.xml"))
			require.NoError(t, err)
			eff := reactor.buildEffectiveModule(pom)

			if tc.expectedValue == "" {
				require.Nil(t, eff.javaVersion)
			} else {
				require.NotNil(t, eff.javaVersion)
				require.Equal(t, tc.expectedValue, eff.javaVersion.Value)
				require.Equal(t, tc.expectedKind, eff.javaVersion.Provenance.Kind)
				require.Equal(t, tc.expectedDetail, eff.javaVersion.Provenance.Detail)
				require.Equal(t, "pom.xml", eff.javaVersion.Provenance.SourceFile)
			}
		})
	}
}

func TestMavenSpringBootVersionPrecedenceAndMajors(t *testing.T) {
	tests := []struct {
		name         string
		pomXML       string
		wantMajor    int
		wantMinor    int
		wantPatch    int
		wantRaw      string
		wantProvKind string
	}{
		{
			name: "boot 2.x from starter parent",
			pomXML: `<project>
				<parent>
					<groupId>org.springframework.boot</groupId>
					<artifactId>spring-boot-starter-parent</artifactId>
					<version>2.7.18</version>
					<relativePath/>
				</parent>
				<artifactId>app</artifactId>
			</project>`,
			wantMajor: 2, wantMinor: 7, wantPatch: 18, wantRaw: "2.7.18", wantProvKind: ProvenancePOMParent,
		},
		{
			name: "boot 4.x from BOM",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<properties><spring-boot.version>4.0.0-M2</spring-boot.version></properties>
				<dependencyManagement>
					<dependencies>
						<dependency>
							<groupId>org.springframework.boot</groupId>
							<artifactId>spring-boot-dependencies</artifactId>
							<version>${spring-boot.version}</version>
							<type>pom</type>
							<scope>import</scope>
						</dependency>
					</dependencies>
				</dependencyManagement>
			</project>`,
			wantMajor: 4, wantMinor: 0, wantPatch: 0, wantRaw: "4.0.0-M2", wantProvKind: ProvenancePOMBOM,
		},
		{
			name: "boot 5.x from plugin",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<build>
					<plugins>
						<plugin>
							<groupId>org.springframework.boot</groupId>
							<artifactId>spring-boot-maven-plugin</artifactId>
							<version>5.1.2-SNAPSHOT</version>
						</plugin>
					</plugins>
				</build>
			</project>`,
			wantMajor: 5, wantMinor: 1, wantPatch: 2, wantRaw: "5.1.2-SNAPSHOT", wantProvKind: ProvenancePOMPlugin,
		},
		{
			name: "boot 3.x from plugin without groupId",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<build>
					<plugins>
						<plugin>
							<artifactId>spring-boot-maven-plugin</artifactId>
							<version>3.4.5</version>
						</plugin>
					</plugins>
				</build>
			</project>`,
			wantMajor: 3, wantMinor: 4, wantPatch: 5, wantRaw: "3.4.5", wantProvKind: ProvenancePOMPlugin,
		},
		{
			name: "boot 3.x from starter dependency",
			pomXML: `<project>
				<artifactId>app</artifactId>
				<dependencies>
					<dependency>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-starter-web</artifactId>
						<version>3.5.0</version>
					</dependency>
				</dependencies>
			</project>`,
			wantMajor: 3, wantMinor: 5, wantPatch: 0, wantRaw: "3.5.0", wantProvKind: ProvenancePOMDependency,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRepoFiles(t, map[string]string{"pom.xml": tc.pomXML})
			resolvedRoot, err := filepath.EvalSymlinks(root)
			require.NoError(t, err)
			reactor := newMavenReactor(resolvedRoot)
			pom, err := reactor.loadPOM(filepath.Join(resolvedRoot, "pom.xml"))
			require.NoError(t, err)
			eff := reactor.buildEffectiveModule(pom)

			require.NotNil(t, eff.springBootVersion)
			require.Equal(t, tc.wantMajor, eff.springBootVersion.Major)
			require.Equal(t, tc.wantMinor, eff.springBootVersion.Minor)
			require.Equal(t, tc.wantPatch, eff.springBootVersion.Patch)
			require.Equal(t, tc.wantRaw, eff.springBootVersion.Raw)
			require.Equal(t, tc.wantProvKind, eff.springBootVersion.Provenance.Kind)
		})
	}
}

func TestMavenParentProfileFileActivationRelativeToChild(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>parent</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<modules>
				<module>svc-with-java</module>
				<module>svc-no-java</module>
			</modules>
			<profiles>
				<profile>
					<id>boot-app</id>
					<activation>
						<file>
							<exists>src/main/java</exists>
						</file>
					</activation>
					<build>
						<plugins>
							<plugin>
								<groupId>org.springframework.boot</groupId>
								<artifactId>spring-boot-maven-plugin</artifactId>
								<version>3.4.2</version>
							</plugin>
						</plugins>
					</build>
				</profile>
				<profile>
					<id>default-props</id>
					<activation>
						<activeByDefault>true</activeByDefault>
					</activation>
					<properties>
						<java.version>21</java.version>
					</properties>
				</profile>
			</profiles>
		</project>`,
		"svc-with-java/pom.xml": `<project>
			<parent>
				<groupId>com.example</groupId>
				<artifactId>parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>svc-with-java</artifactId>
		</project>`,
		"svc-with-java/src/main/java/com/example/App.java": "package com.example;\npublic class App {}\n",
		"svc-no-java/pom.xml": `<project>
			<parent>
				<groupId>com.example</groupId>
				<artifactId>parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>svc-no-java</artifactId>
		</project>`,
	})

	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	reactor := newMavenReactor(resolvedRoot)

	withJavaPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "svc-with-java", "pom.xml"))
	require.NoError(t, err)
	effWith := reactor.buildEffectiveModule(withJavaPOM)
	require.True(t, effWith.hasSpringBootPlugin)
	require.NotNil(t, effWith.javaVersion)
	require.Equal(t, "21", effWith.javaVersion.Value)

	noJavaPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "svc-no-java", "pom.xml"))
	require.NoError(t, err)
	effNo := reactor.buildEffectiveModule(noJavaPOM)
	require.False(t, effNo.hasSpringBootPlugin)
	require.NotNil(t, effNo.javaVersion)
	require.Equal(t, "21", effNo.javaVersion.Value)
}

func TestMavenPropertyInterpolationCycleAndUnresolvedDiagnostics(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>demo</artifactId>
			<version>1.2.3</version>
			<properties>
				<cycleA>${cycleB}</cycleA>
				<cycleB>${cycleA}</cycleB>
				<dep.ver>4.5.6</dep.ver>
				<empty.suffix></empty.suffix>
			</properties>
			<dependencies>
				<dependency>
					<groupId>${project.groupId}</groupId>
					<artifactId>${project.artifactId}-core${empty.suffix}</artifactId>
					<version>${project.version}</version>
				</dependency>
				<dependency>
					<groupId>com.example</groupId>
					<artifactId>cyclic-dep</artifactId>
					<version>${cycleA}</version>
				</dependency>
				<dependency>
					<groupId>com.example</groupId>
					<artifactId>missing-prop-dep</artifactId>
					<version>${undefined.ver}</version>
				</dependency>
				<dependency>
					<groupId>com.example</groupId>
					<artifactId>empty-placeholder-dep</artifactId>
					<version>${}-${   }</version>
				</dependency>
			</dependencies>
		</project>`,
	})

	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	reactor := newMavenReactor(resolvedRoot)
	pom, err := reactor.loadPOM(filepath.Join(resolvedRoot, "pom.xml"))
	require.NoError(t, err)
	eff := reactor.buildEffectiveModule(pom)

	var coreDep *MavenDependency
	for i := range eff.dependencies {
		if eff.dependencies[i].ArtifactID == "demo-core" {
			coreDep = &eff.dependencies[i]
		}
	}
	require.NotNil(t, coreDep)
	require.Equal(t, "com.example", coreDep.GroupID)
	require.Equal(t, "1.2.3", coreDep.Version)

	var unresolvedCodes int
	for _, diag := range reactor.diagnostics {
		if diag.Code == "unresolved_pom_property" {
			require.NotContains(t, diag.Message, "${}", "empty placeholder must not emit unresolved property diagnostic")
			require.NotContains(t, diag.Message, "${empty.suffix}", "explicitly empty property must resolve without warning")
			unresolvedCodes++
		}
	}
	require.GreaterOrEqual(t, unresolvedCodes, 2)
}

func TestMavenWalkModulesDAGDoesNotReportFalseCycle(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>root</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<modules>
				<module>agg-a</module>
				<module>agg-b</module>
			</modules>
		</project>`,
		"agg-a/pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>agg-a</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<modules><module>../shared</module></modules>
		</project>`,
		"agg-b/pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>agg-b</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<modules><module>../shared</module></modules>
		</project>`,
		"shared/pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>shared</artifactId>
			<version>1.0.0</version>
		</project>`,
	})

	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	reactor := newMavenReactor(resolvedRoot)
	rootPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "pom.xml"))
	require.NoError(t, err)
	mods, err := reactor.walkModules(t.Context(), rootPOM)
	require.NoError(t, err)
	require.Len(t, mods, 4)
	for _, diag := range reactor.diagnostics {
		require.NotEqual(t, "module_cycle", diag.Code)
	}
}

func TestMavenRelativePathEmptyDisablesLocalParentLookup(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>parent</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<properties><java.version>21</java.version></properties>
		</project>`,
		"child/pom.xml": `<project>
			<parent>
				<groupId>com.example</groupId>
				<artifactId>parent</artifactId>
				<version>1.0.0</version>
				<relativePath/>
			</parent>
			<artifactId>child</artifactId>
		</project>`,
	})

	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	reactor := newMavenReactor(resolvedRoot)
	childPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "child", "pom.xml"))
	require.NoError(t, err)
	eff := reactor.buildEffectiveModule(childPOM)

	require.Nil(t, eff.javaVersion, "empty <relativePath/> must disable local parent lookup")
}

func TestMavenPluginManagementVsActivePluginAndSkip(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<groupId>com.example</groupId>
			<artifactId>parent</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<build>
				<pluginManagement>
					<plugins>
						<plugin>
							<groupId>org.springframework.boot</groupId>
							<artifactId>spring-boot-maven-plugin</artifactId>
							<version>3.4.0</version>
						</plugin>
					</plugins>
				</pluginManagement>
			</build>
		</project>`,
		"managed-only/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>parent</artifactId><version>1.0.0</version></parent>
			<artifactId>managed-only</artifactId>
		</project>`,
		"skipped-true/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>parent</artifactId><version>1.0.0</version></parent>
			<artifactId>skipped-true</artifactId>
			<build>
				<plugins>
					<plugin>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-maven-plugin</artifactId>
						<configuration><skip>true</skip></configuration>
					</plugin>
				</plugins>
			</build>
		</project>`,
		"repackage-none/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>parent</artifactId><version>1.0.0</version></parent>
			<artifactId>repackage-none</artifactId>
			<build>
				<plugins>
					<plugin>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-maven-plugin</artifactId>
						<executions>
							<execution>
								<id>repackage</id>
								<phase>none</phase>
							</execution>
						</executions>
					</plugin>
				</plugins>
			</build>
		</project>`,
	})

	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	reactor := newMavenReactor(resolvedRoot)

	managedPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "managed-only", "pom.xml"))
	require.NoError(t, err)
	effManaged := reactor.buildEffectiveModule(managedPOM)
	require.False(t, effManaged.hasSpringBootPlugin)
	require.NotNil(t, effManaged.springBootVersion)
	require.Equal(t, "3.4.0", effManaged.springBootVersion.Raw)

	skipPOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "skipped-true", "pom.xml"))
	require.NoError(t, err)
	effSkip := reactor.buildEffectiveModule(skipPOM)
	require.True(t, effSkip.hasSpringBootPlugin)
	require.True(t, effSkip.springBootPluginSkipped)

	phaseNonePOM, err := reactor.loadPOM(filepath.Join(resolvedRoot, "repackage-none", "pom.xml"))
	require.NoError(t, err)
	effPhaseNone := reactor.buildEffectiveModule(phaseNonePOM)
	require.True(t, effPhaseNone.hasSpringBootPlugin)
	require.True(t, effPhaseNone.springBootPluginSkipped)
}
