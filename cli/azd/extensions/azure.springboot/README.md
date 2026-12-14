# Azure Spring Boot Extension (`azure.springboot`)

`azure.springboot` is a **preview** provider extension (`azd >= 1.37.2`) that adds `host: springbootapp` for Maven-based Java Spring Boot services on Azure Container Apps. It uses standard `azd` workflows (`azd init`, `up`, `provision`, `package`, `deploy`, `down`) with no custom CLI verbs and no user-authored `Dockerfile`.

For architecture, package layout, deployment binding rules, and security invariants, see [docs/design.md](docs/design.md).

## Prerequisites

- **azd** `1.37.2` or newer
- **JDK 17+** (application and dependency bytecode targeting Java 17, 21, or 25 LTS is supported automatically)
- **Docker** (for building the generated `mcr.microsoft.com/openjdk/jdk:{17,21,25}-ubuntu` image)
- **Bicep** (`azd` can install it automatically when missing)
- **Go 1.26.4+** (only when building the extension from source)

## Local Development Installation

From `cli/azd/extensions/azure.springboot/`, build and install a local bundle:

```shell
azd extension install microsoft.azd.extensions --version 0.14.0
azd x build --skip-install
azd x pack --bundle --output azure-springboot-local.zip
azd extension install azure-springboot-local.zip --force
azd extension show azure.springboot
```

The final command should report `Source: bundle` and the installed version. Use the same `azd` executable and profile (`AZD_CONFIG_DIR` as an absolute path if customized) for installation and project commands.

## Quickstart (`azure.yaml`)

Point each Spring Boot service to a Maven Wrapper project containing `pom.xml`, `src/`, and a checked-in platform wrapper (`mvnw` on Unix, `mvnw.cmd` on Windows) plus `.mvn/wrapper/maven-wrapper.properties` at the service root or a contained ancestor directory (supporting multi-module Maven reactors):

```yaml
services:
  app:
    project: .
    language: java
    host: springbootapp
```

- `springbootapp` accepts standard `azd` service properties only and rejects unknown top-level keys before authentication or Azure calls.
- Packaging runs core `azd`'s native Maven build and stages `app.jar` with an extension-owned non-root Java 17/21/25 LTS `Dockerfile` (auto-selected from compiled bytecode) in an isolated temporary directory; project `Dockerfile` and `.dockerignore` files are ignored.
- Service deployment uses a project-owned Bicep module (`service.module`, defaulting to the service name inside `infra.path`) with `<module>.bicep` and `<module>.parameters.json`.

## Supported Database Modes

The extension infers each service's database mode from Spring Boot classpath properties/YAML, active profiles, POM/JAR dependencies, and deployed Container App environment settings (see [Datasource Discovery](docs/design.md#datasource-discovery-internalspringmodel)):

- **Database-free**: Services with no database runtime dependencies or authored datasource settings skip all PostgreSQL prompts, outputs, and SQL setup — including alongside PostgreSQL services in multi-service projects.
- **H2**: Pure H2 services skip PostgreSQL preparation. Multi-profile services that default to H2 locally while also declaring PostgreSQL + Azure Entra JDBC dependencies defer selection until provisioning/deployment.
- **PostgreSQL (Entra Managed Identity)**: Supports system-assigned identity or one explicitly configured attached UAMI (`sslmode=verify-full`, no passwords). Multiple PostgreSQL `springbootapp` services in one project may target distinct databases, roles, and managed identities on the same Flexible Server or on separate Flexible Servers (via `SERVICE_<KEY>_DATABASE_SERVER_ID` / `_HOST` / `_OUTBOUND_IPS` root outputs).

## PostgreSQL Administrator Selection

### Interactive (`azd up` / `azd provision`)

Run `azd up` normally — no manual environment variables are required. After `azd`'s standard subscription/location prompts, `preprovision` prompts for:
1. A missing PostgreSQL Entra **User object ID** (defaulting to the signed-in `azd` User).
2. The selected User's **principal name**.

Valid configured `DATABASE_ADMIN_OBJECT_ID` and `DATABASE_ADMIN_NAME` values bypass prompts and persist across users. Fresh PostgreSQL templates must use the deferred `main.parameters.json` bindings documented in [docs/design.md](docs/design.md#deferred-administrator-bindings-preprovision).

### Non-Interactive (`--no-prompt`)

Provide `DATABASE_ADMIN_NAME` (and optionally `DATABASE_ADMIN_OBJECT_ID` to select another User; omitted IDs default to the signed-in User) alongside normal `azd` subscription/location inputs before running `azd up --no-prompt` or `azd provision --no-prompt`. An `azd` User login is required on the Entra PostgreSQL path (service principals are not supported).

## Operational Notes

- **Local `postprovision` SQL setup**: Privileged `pgaadauth` role creation and least-privilege `public`-schema grants run locally during `postprovision` over hostname-verified TLS. Your network must permit outbound **TCP 5432** to Azure PostgreSQL.
- **Temporary bootstrap access & recovery**: The extension temporarily opens an owned `0.0.0.0–255.255.255.255` firewall rule (and temporary caller admin if needed), records ownership under `.azure/spring-postgres-bootstrap/`, and verifies removal before marking readiness. Do not delete `.azure/spring-postgres-bootstrap/` while cleanup recovery is pending; rerun `azd provision` to recover interrupted runs.
- **Application-owned schema**: Bootstrap verifies the app's managed-identity login and least-privilege grants (`CONNECT` on the database plus `USAGE`/`CREATE` on `public`), not application table creation. Spring startup owns schema/data SQL (`spring.sql.init.mode=always`). `predeploy` verifies readiness and fingerprints without running admin SQL; rerun `azd provision` to reconcile SQL drift.
- **Internal state**: Do not hand-edit or copy `SPRING_DATABASE_USER_ACCESS_TENANT_ID`, `SPRING_DATABASE_ACCESS_CONFIGURED`, or `SPRING_DATABASE_PROVISIONED_*` across environments.

## Maven Project Detection (`internal/springmodel`)

`springmodel.DetectMavenProject` statically analyzes Maven-based Spring Boot repositories offline (no `mvn` execution or network access) and produces deterministic, JSON-serializable metadata for downstream tooling.

### Supported Maven Project Shapes

- **Single-module and multi-module reactors**: Recursive `<modules>` traversal with symlink containment, cycle detection, and deterministic lexical ordering.
- **Packaging & Boot versions**: `jar` and `war` services across Spring Boot 2.x, 3.x, 4.x, and 5.x+ (parent POM, `spring-boot-dependencies` BOM-only, plugin, or starter version resolution).
- **Parent inheritance & static profiles**: Contained local `<parent>` chains honoring `<relativePath>` (including `<relativePath/>`), property interpolation, and inherited/local `<profiles>` activated by `<activeByDefault>true</activeByDefault>` or `<file><exists|missing>` relative to the child module directory.
- **Module classification**: Distinguishes runnable Spring Boot services from skipped `parent_pom`, `library`, `test_only`, `build_only`, and `non_spring` modules, respecting `<build><plugins>` vs `<build><pluginManagement>`, `<skip>true</skip>`, and `repackage` `<phase>none</phase>`.
- **Networking, Actuator & sibling links**: Extracts explicit `server.port` / `management.server.port` (omitted when unset rather than fabricating `8080`), normalized `server.servlet.context-path`, Actuator defaults/overrides, active and available profiles, and sibling localhost/loopback `ServiceReferences` (both `${ENV_VAR:url}` and literal URLs).
- **Dependency classification**: Classifies effective runtime/compile dependencies (excluding `test` and `system` scopes) into the initial four Azure resource kinds (`postgresql`, `azure-storage`, `azure-servicebus`, `azure-keyvault`) while preserving all other runtime/compile dependencies in `OtherDependencies`.

### Static-Analysis Limitations

- **No Maven runtime resolution**: External parent POMs, remote BOMs, transitive dependencies, and CLI `-P` profile flags are not resolved from Maven repositories.
- **Externalized Spring configuration**: Properties served exclusively by Spring Cloud Config Server (`configserver:`) or runtime environment variables without defaults are not statically available and emit non-blocking diagnostics.
- **Complex profile expressions & ambiguous references**: Complex `spring.config.activate.on-profile` boolean expressions (such as `&` / `|`), ambiguous sibling port+context-path collisions, and multiple `@SpringBootApplication` classes without `start-class`/`mainClass` are reported via non-blocking diagnostics rather than failing detection.

## Testing

The extension test suite is self-contained and does not vendor external application repositories:

```shell
go test ./...
```

To run the opt-in external repository detection check against a local Maven Spring Boot clone:

```shell
AZD_SPRINGBOOT_DETECT_REPO=/path/to/repo go test -v ./internal/springmodel -run TestDetectExternalMavenRepository
```

