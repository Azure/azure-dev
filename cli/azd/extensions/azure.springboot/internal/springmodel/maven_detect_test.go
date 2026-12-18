// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package springmodel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetectMavenProjectNonMatch(t *testing.T) {
	t.Run("no pom.xml", func(t *testing.T) {
		root := writeRepoFiles(t, map[string]string{
			"README.md": "hello",
		})
		res, err := DetectMavenProject(t.Context(), root)
		require.NoError(t, err)
		require.False(t, res.Matched)
		require.Empty(t, res.Services)
	})

	t.Run("plain maven non-spring repo", func(t *testing.T) {
		root := writeRepoFiles(t, map[string]string{
			"pom.xml": `<project>
				<groupId>com.example</groupId>
				<artifactId>plain-cli</artifactId>
				<version>1.0.0</version>
			</project>`,
			"src/main/java/com/example/Main.java": "package com.example;\n" +
				"public class Main { public static void main(String[] args) {} }\n",
		})
		res, err := DetectMavenProject(t.Context(), root)
		require.NoError(t, err)
		require.False(t, res.Matched)
	})
}

func TestDetectMavenProjectSingleModuleJarAndWarAndBOMOnly(t *testing.T) {
	t.Run("single module jar with omitted port and default actuator", func(t *testing.T) {
		root := writeRepoFiles(t, map[string]string{
			"mvnw": "#!/bin/sh\n",
			"pom.xml": `<project>
				<parent>
					<groupId>org.springframework.boot</groupId>
					<artifactId>spring-boot-starter-parent</artifactId>
					<version>3.4.3</version>
					<relativePath/>
				</parent>
				<groupId>com.example</groupId>
				<artifactId>demo-api</artifactId>
				<name>Demo API</name>
				<properties><java.version>21</java.version></properties>
				<dependencies>
					<dependency>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-starter-web</artifactId>
					</dependency>
					<dependency>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-starter-actuator</artifactId>
					</dependency>
					<dependency>
						<groupId>org.postgresql</groupId>
						<artifactId>postgresql</artifactId>
						<scope>runtime</scope>
					</dependency>
				</dependencies>
			</project>`,
			"src/main/java/com/example/DemoApplication.java": `package com.example;
import org.springframework.boot.autoconfigure.SpringBootApplication;
// @SpringBootApplication in comment ignored
@SpringBootApplication
public class DemoApplication {}
`,
			"src/main/resources/application.yml":              "server:\n  servlet:\n    context-path: /petclinic/\n",
			"src/main/resources/application-azure.yml":        "spring:\n  datasource:\n    url: jdbc:postgresql://db/app\n",
			"src/main/resources/application-local.properties": "server.port=8081\n",
		})

		res, err := DetectMavenProject(t.Context(), root)
		require.NoError(t, err)
		require.True(t, res.Matched)
		require.Equal(t, "maven", res.BuildTool)
		require.True(t, res.HasWrapper)
		require.Len(t, res.Services, 1)

		svc := res.Services[0]
		require.Equal(t, ".", svc.ModulePath)
		require.Equal(t, "com.example", svc.GroupID)
		require.Equal(t, "demo-api", svc.ArtifactID)
		require.Equal(t, "Demo API", svc.Name)
		require.Equal(t, "jar", svc.Packaging)
		require.Equal(t, 0, svc.ApplicationPort, "omitted server.port must not fabricate 8080")
		require.Equal(t, 0, svc.ManagementPort, "omitted management.server.port must remain 0")
		require.Equal(t, "/petclinic", svc.ContextPath)
		require.NotNil(t, svc.EntryPoint)
		require.Equal(t, "com.example.DemoApplication", svc.EntryPoint.ClassName)
		require.Equal(t, ProvenanceJavaSource, svc.EntryPoint.Provenance.Kind)
		require.NotNil(t, svc.JavaVersion)
		require.Equal(t, "21", svc.JavaVersion.Value)
		require.NotNil(t, svc.SpringBootVersion)
		require.Equal(t, 3, svc.SpringBootVersion.Major)
		require.Equal(t, "3.4.3", svc.SpringBootVersion.Raw)
		require.NotNil(t, svc.Actuator)
		require.True(t, svc.Actuator.Enabled)
		require.Equal(t, "/actuator", svc.Actuator.BasePath)
		require.Equal(t, "/actuator/health", svc.Actuator.HealthPath)
		require.Equal(t, "/actuator/health/liveness", svc.Actuator.LivenessPath)
		require.Equal(t, "/actuator/health/readiness", svc.Actuator.ReadinessPath)
		require.Equal(t, ProvenanceDefault, svc.Actuator.Provenance.Kind)
		require.Equal(t, []string{"azure", "local"}, svc.AvailableProfiles)
		require.Empty(t, svc.ActiveProfiles)
		require.Len(t, svc.Resources, 1)
		require.Equal(t, ResourceKindPostgreSQL, svc.Resources[0].Kind)
	})

	t.Run("BOM-only war with Boot 5 and custom actuator", func(t *testing.T) {
		root := writeRepoFiles(t, map[string]string{
			"pom.xml": `<project>
				<groupId>com.example</groupId>
				<artifactId>war-app</artifactId>
				<version>1.0.0</version>
				<packaging>war</packaging>
				<dependencyManagement>
					<dependencies>
						<dependency>
							<groupId>org.springframework.boot</groupId>
							<artifactId>spring-boot-dependencies</artifactId>
							<version>5.0.0-M1</version>
							<type>pom</type>
							<scope>import</scope>
						</dependency>
					</dependencies>
				</dependencyManagement>
				<dependencies>
					<dependency>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-starter-web</artifactId>
					</dependency>
					<dependency>
						<groupId>org.springframework.boot</groupId>
						<artifactId>spring-boot-starter-actuator</artifactId>
					</dependency>
				</dependencies>
			</project>`,
			"src/main/java/com/example/WarApp.java": `package com.example;
import org.springframework.boot.SpringApplication;
import org.springframework.boot.SpringBootConfiguration;
@SpringBootConfiguration
public class WarApp {
	public static void main(String[] args) { SpringApplication.run(WarApp.class, args); }
}
`,
			"src/main/resources/application.properties": "" +
				"server.port=${SERVER_PORT:8082}\n" +
				"management.server.port=${MGMT_PORT:9090}\n" +
				"management.endpoints.web.base-path=/manage/\n" +
				"management.endpoint.health.probes.enabled=true\n" +
				"spring.profiles.active=prod\n",
		})

		res, err := DetectMavenProject(t.Context(), root)
		require.NoError(t, err)
		require.True(t, res.Matched)
		require.Len(t, res.Services, 1)
		svc := res.Services[0]
		require.Equal(t, "war", svc.Packaging)
		require.Nil(t, svc.JavaVersion, "omitted Java version must remain nil")
		require.NotNil(t, svc.SpringBootVersion)
		require.Equal(t, 5, svc.SpringBootVersion.Major)
		require.Equal(t, 8082, svc.ApplicationPort)
		require.Equal(t, 9090, svc.ManagementPort)
		require.Equal(t, []string{"prod"}, svc.ActiveProfiles)
		require.NotNil(t, svc.Actuator)
		require.Equal(t, "/manage", svc.Actuator.BasePath)
		require.True(t, svc.Actuator.ProbesEnabled)
		require.Equal(t, "/manage/health", svc.Actuator.HealthPath)
		require.Equal(t, ProvenanceSpringConfig, svc.Actuator.Provenance.Kind)
		require.Equal(t, "src/main/resources/application.properties", svc.Actuator.Provenance.SourceFile)
	})
}

func TestDetectMavenProjectMultiModuleSkipReasonsAndServiceReferences(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"mvnw.cmd": "@echo off\r\n",
		"pom.xml": `<project>
			<parent>
				<groupId>org.springframework.boot</groupId>
				<artifactId>spring-boot-starter-parent</artifactId>
				<version>3.4.1</version>
				<relativePath/>
			</parent>
			<groupId>org.springframework.samples.petclinic</groupId>
			<artifactId>petclinic-parent</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<properties><java.version>21</java.version></properties>
			<modules>
				<module>api-gateway</module>
				<module>customers-service</module>
				<module>vets-service</module>
				<module>common-lib</module>
				<module>e2e-tests</module>
				<module>build-tools</module>
				<module>plain-util</module>
			</modules>
		</project>`,
		"api-gateway/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>api-gateway</artifactId>
			<dependencies>
				<dependency>
					<groupId>org.springframework.cloud</groupId>
					<artifactId>spring-cloud-starter-gateway</artifactId>
				</dependency>
			</dependencies>
		</project>`,
		"api-gateway/src/main/java/com/petclinic/GatewayApp.java": `package com.petclinic;
@SpringBootApplication
public class GatewayApp {}
`,
		"api-gateway/src/main/resources/application.yml": `server:
  port: 8080
petclinic:
  customers-url: ${CUSTOMERS_SERVICE_URL:http://localhost:8081}
  vets-url: http://127.0.0.1:8082/vets
`,
		"customers-service/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>customers-service</artifactId>
			<dependencies>
				<dependency>
					<groupId>org.springframework.boot</groupId>
					<artifactId>spring-boot-starter-web</artifactId>
				</dependency>
				<dependency>
					<groupId>com.azure.spring</groupId>
					<artifactId>spring-cloud-azure-starter-jdbc-postgresql</artifactId>
				</dependency>
			</dependencies>
		</project>`,
		"customers-service/src/main/java/com/petclinic/CustomersApp.java": `package com.petclinic;
@SpringBootApplication
public class CustomersApp {}
`,
		"customers-service/src/main/resources/application.yml": "server:\n  port: 8081\n",
		"vets-service/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>vets-service</artifactId>
			<dependencies>
				<dependency>
					<groupId>org.springframework.boot</groupId>
					<artifactId>spring-boot-starter-web</artifactId>
				</dependency>
			</dependencies>
		</project>`,
		"vets-service/src/main/java/com/petclinic/VetsApp.java": `package com.petclinic;
@SpringBootApplication
public class VetsApp {}
`,
		"vets-service/src/main/resources/application.yml": "server:\n  port: 8082\n  servlet:\n    context-path: /vets\n",
		"common-lib/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>common-lib</artifactId>
			<dependencies>
				<dependency>
					<groupId>org.springframework.boot</groupId>
					<artifactId>spring-boot-starter</artifactId>
				</dependency>
			</dependencies>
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
		"common-lib/src/main/java/com/petclinic/Dto.java": "package com.petclinic;\npublic class Dto {}\n",
		"e2e-tests/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>e2e-tests</artifactId>
		</project>`,
		"e2e-tests/src/test/java/com/petclinic/E2ETest.java": "package com.petclinic;\npublic class E2ETest {}\n",
		"build-tools/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>build-tools</artifactId>
		</project>`,
		"plain-util/pom.xml": `<project>
			<parent>
				<groupId>org.springframework.samples.petclinic</groupId>
				<artifactId>petclinic-parent</artifactId>
				<version>1.0.0</version>
			</parent>
			<artifactId>plain-util</artifactId>
		</project>`,
		"plain-util/src/main/java/com/petclinic/Util.java": "package com.petclinic;\npublic class Util {}\n",
	})

	res1, err := DetectMavenProject(t.Context(), root)
	require.NoError(t, err)
	require.True(t, res1.Matched)
	require.True(t, res1.HasWrapper)
	require.Len(t, res1.Services, 3)

	// Verify services are sorted by ModulePath.
	require.Equal(t, "api-gateway", res1.Services[0].ModulePath)
	require.Equal(t, "customers-service", res1.Services[1].ModulePath)
	require.Equal(t, "vets-service", res1.Services[2].ModulePath)

	// Verify sibling ServiceReferences on api-gateway (both placeholder and literal URL).
	gwRefs := res1.Services[0].ServiceReferences
	require.Len(t, gwRefs, 2)
	require.Equal(t, "customers-service", gwRefs[0].TargetModule)
	require.Equal(t, "petclinic.customers-url", gwRefs[0].PropertyKey)
	require.Equal(t, "CUSTOMERS_SERVICE_URL", gwRefs[0].EnvVar)
	require.Equal(t, "api-gateway/src/main/resources/application.yml", gwRefs[0].Provenance.SourceFile)

	require.Equal(t, "vets-service", gwRefs[1].TargetModule)
	require.Equal(t, "petclinic.vets-url", gwRefs[1].PropertyKey)
	require.Equal(t, "", gwRefs[1].EnvVar)

	// Verify all 5 skip reasons.
	skipByPath := map[string]string{}
	for _, s := range res1.SkippedModules {
		skipByPath[s.ModulePath] = s.Reason
	}
	require.Equal(t, SkipReasonParentPOM, skipByPath["."])
	require.Equal(t, SkipReasonLibrary, skipByPath["common-lib"])
	require.Equal(t, SkipReasonTestOnly, skipByPath["e2e-tests"])
	require.Equal(t, SkipReasonBuildOnly, skipByPath["build-tools"])
	require.Equal(t, SkipReasonNonSpring, skipByPath["plain-util"])

	// Verify byte-for-byte JSON determinism across repeated runs and otherDependencies JSON key.
	res2, err := DetectMavenProject(t.Context(), root)
	require.NoError(t, err)
	b1, err := json.Marshal(res1)
	require.NoError(t, err)
	b2, err := json.Marshal(res2)
	require.NoError(t, err)
	require.Equal(t, string(b1), string(b2))
	require.Contains(t, string(b1), `"otherDependencies"`)
	require.NotContains(t, string(b1), `"unknownDependencies"`)
}

func TestDetectMavenProjectAmbiguousServiceRefAndPartialConfig(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<parent>
				<groupId>org.springframework.boot</groupId>
				<artifactId>spring-boot-starter-parent</artifactId>
				<version>3.4.0</version>
				<relativePath/>
			</parent>
			<groupId>com.example</groupId>
			<artifactId>multi</artifactId>
			<version>1.0.0</version>
			<packaging>pom</packaging>
			<modules>
				<module>caller</module>
				<module>target-a</module>
				<module>target-b</module>
			</modules>
		</project>`,
		"caller/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>multi</artifactId><version>1.0.0</version></parent>
			<artifactId>caller</artifactId>
		</project>`,
		"caller/src/main/java/com/example/CallerA.java": `package com.example;
@SpringBootApplication
public class CallerA {}
`,
		"caller/src/main/java/com/example/CallerB.java": `package com.example;
@SpringBootApplication
public class CallerB {}
`,
		"caller/src/main/resources/application.yml": `server:
  port: 8090
spring:
  config:
    import: optional:configserver:http://localhost:8888
backend:
  url: http://localhost:8080/items
---
spring:
  config:
    activate:
      on-profile: "!kubernetes & prod"
`,
		"target-a/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>multi</artifactId><version>1.0.0</version></parent>
			<artifactId>target-a</artifactId>
		</project>`,
		"target-a/src/main/java/com/example/TargetA.java": "package com.example;\n" +
			"@SpringBootApplication\npublic class TargetA {}\n",
		"target-b/pom.xml": `<project>
			<parent><groupId>com.example</groupId><artifactId>multi</artifactId><version>1.0.0</version></parent>
			<artifactId>target-b</artifactId>
		</project>`,
		"target-b/src/main/java/com/example/TargetB.java": "package com.example;\n" +
			"@SpringBootApplication\npublic class TargetB {}\n",
	})

	res, err := DetectMavenProject(t.Context(), root)
	require.NoError(t, err)
	require.True(t, res.Matched)
	require.Len(t, res.Services, 3)

	// target-a and target-b both omit server.port -> both default to 8080 internally -> ambiguous collision.
	require.Empty(t, res.Services[0].ServiceReferences)

	codes := map[string]bool{}
	for _, d := range res.Diagnostics {
		codes[d.Code] = true
	}
	require.True(t, codes["ambiguous_service_reference"])
	require.True(t, codes["multiple_entry_points"])
	require.True(t, codes["partial_spring_config"])
}

func TestScanJavaEntryPointsPropagatesContextCancellation(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"src/main/java/com/example/App.java": "package com.example;\n@SpringBootApplication\npublic class App {}\n",
	})
	resolvedRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var diagnostics []DetectionDiagnostic
	_, _, err = scanJavaEntryPoints(ctx, resolvedRoot, resolvedRoot, ".", &diagnostics)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResolveSpringPlaceholderDefaultSkipsNonDefaulted(t *testing.T) {
	require.Equal(t, "${ENV} - 8080", resolveSpringPlaceholderDefault("${ENV} - ${PORT:8080}"))
	require.Equal(t, "8081-${UNSET}-/api", resolveSpringPlaceholderDefault("${A:8081}-${UNSET}-${B:/api}"))
}

func TestReadBoundedFileEnforcesLimit(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"small.txt": "hello",
		"large.txt": "0123456789abcdef",
	})
	data, err := readBoundedFile(filepath.Join(root, "small.txt"), 8)
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))

	_, err = readBoundedFile(filepath.Join(root, "large.txt"), 8)
	require.Error(t, err)
}

func TestDetectMavenProjectStartClassDisambiguatesMultipleEntryPoints(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pom.xml": `<project>
			<parent>
				<groupId>org.springframework.boot</groupId>
				<artifactId>spring-boot-starter-parent</artifactId>
				<version>3.4.0</version>
				<relativePath/>
			</parent>
			<groupId>com.example</groupId>
			<artifactId>disambiguated</artifactId>
			<properties>
				<start-class>com.example.AppTwo</start-class>
			</properties>
		</project>`,
		"src/main/java/com/example/AppOne.java": "package com.example;\n@SpringBootApplication\npublic class AppOne {}\n",
		"src/main/java/com/example/AppTwo.java": "package com.example;\n@SpringBootApplication\npublic class AppTwo {}\n",
	})

	res, err := DetectMavenProject(t.Context(), root)
	require.NoError(t, err)
	require.True(t, res.Matched)
	require.Len(t, res.Services, 1)
	require.NotNil(t, res.Services[0].EntryPoint)
	require.Equal(t, "com.example.AppTwo", res.Services[0].EntryPoint.ClassName)
	for _, d := range res.Diagnostics {
		require.NotEqual(t, "multiple_entry_points", d.Code)
	}
}

// TestDetectExternalMavenRepository is an opt-in Layer 2 verification test gated on
// AZD_SPRINGBOOT_DETECT_REPO. When set to a local clone path, it runs DetectMavenProject
// and logs the deterministic JSON result for inspection.
func TestDetectExternalMavenRepository(t *testing.T) {
	repoDir := os.Getenv("AZD_SPRINGBOOT_DETECT_REPO")
	if repoDir == "" {
		t.Skip("AZD_SPRINGBOOT_DETECT_REPO is not set")
	}

	res, err := DetectMavenProject(t.Context(), repoDir)
	require.NoError(t, err)
	require.True(t, res.Matched, "expected external repository %s to match Maven Spring Boot detection", repoDir)
	require.Equal(t, "maven", res.BuildTool)
	require.NotEmpty(t, res.Services)

	// Verify determinism on the external repository.
	res2, err := DetectMavenProject(t.Context(), repoDir)
	require.NoError(t, err)
	b1, err := json.MarshalIndent(res, "", "  ")
	require.NoError(t, err)
	b2, err := json.MarshalIndent(res2, "", "  ")
	require.NoError(t, err)
	require.Equal(t, string(b1), string(b2))

	t.Logf("Detected %d services, %d skipped modules, %d diagnostics:\n%s",
		len(res.Services), len(res.SkippedModules), len(res.Diagnostics), string(b1))
}
