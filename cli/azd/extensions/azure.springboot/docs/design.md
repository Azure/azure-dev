# `azure.springboot` Design

`azure.springboot` is a provider-only `azd` extension (`host: springbootapp`, `azd >= 1.37.2`) that packages Maven Spring Boot services for Azure Container Apps, deploys project-owned Bicep service modules, and reconciles Entra-authenticated PostgreSQL access — without adding custom CLI verbs or modifying `azd` core.

## Architecture & Lifecycle Flow

```mermaid
flowchart LR
  A["preprovision<br/>Validate services &amp; prepare<br/>Entra PG admin inputs"] --> B["Root Bicep<br/>Provision ACA, ACR,<br/>identities &amp; PostgreSQL"]
  B --> C["postprovision<br/>Verify ARM outputs &amp; run<br/>local TLS pgaadauth grants"]
  C --> D["package &amp; publish<br/>Core Maven JAR -> Java 17<br/>MCR image -> ACR push"]
  D --> E["predeploy &amp; deploy<br/>Check access fingerprint &amp;<br/>deploy &lt;service&gt;.bicep"]
```

Packages under `cli/azd/extensions/azure.springboot/internal/` form an acyclic dependency graph (`cmd` -> `lifecycle` -> `{postgres, deploy, packaging, springmodel}` -> `exterrors`):

| Package | Responsibility |
| --- | --- |
| `internal/cmd` | Hidden Cobra root (`listen`, `version`, `metadata`) and `ExtensionHost` wiring for `springbootapp` + lifecycle hooks (`preprovision`, `postprovision`, `prebuild`, `predeploy`). |
| `internal/lifecycle` | Orchestrates lifecycle hooks, `DATABASE_ADMIN_*` prompting/validation, multi-service database compatibility, and `.env` readiness fingerprints. |
| `internal/packaging` | Validates `azure.yaml` service keys and contained Maven Wrapper layout, selects the matching Java 17/21/25 LTS runtime from bytecode, and builds a non-root `mcr.microsoft.com/openjdk/jdk:{17,21,25}-ubuntu` image in an isolated temp directory. |
| `internal/springmodel` | Pure static analyzer (`0` Azure SDK / gRPC imports) for Spring properties/YAML, active profiles, `configserver:` imports, POMs, and packaged `BOOT-INF` JAR dependencies. |
| `internal/deploy` | `springbootapp` `ServiceTarget`, ARM root-deployment ownership/output verification, `<service>.bicep` deployment, and Container App readiness/endpoint validation. |
| `internal/postgres` | PostgreSQL Flexible Server verification, exact `aca-<ip>` firewall checks, local `postprovision` temporary firewall/caller-admin recovery, and `pgaadauth` SQL role/grant reconciliation. |
| `internal/exterrors` | Structured validation/configuration errors and URL credential/query/fragment redaction (`NonDisclosureError`). |

## Service & Packaging Contract

- **Service schema**: `springbootapp` accepts only standard `azd` service fields (`project`, `language`, `host`, `module`, `resourceGroup`, `resourceName`, `apiVersion`, `dist`, `output`, `image`, `k8s`, `infra`, `uses`, `env`, `hooks`, `condition`, `remoteBuild`). Any unknown top-level property — including empty or null values — is rejected before authentication, environment writes, or Azure mutations (sorted offending names only; values are never printed).
- **Unique service keys**: Distinct `springbootapp` services whose names normalize to the same `environment.Key` (for example, `api-web` and `api_web`) are rejected before provisioning, building, or deploying so per-service `.env` outputs and readiness keys cannot collide.
- **Maven Wrapper & layout**: Each service requires `pom.xml` and `src/` at its service root and a regular, project-contained platform wrapper (`mvnw.cmd` on Windows, `mvnw` on Unix) paired with `.mvn/wrapper/maven-wrapper.properties` at the service root or a contained ancestor directory (supporting multi-module Maven reactors). Nearer symlinked, outside-project, or incomplete wrappers fail closed rather than falling through to an ancestor.
- **JAR & container staging**: Core `azd`'s native Maven framework provider builds the Spring Boot executable JAR (`app.jar`, `framework: maven`). `springbootapp` inspects `BOOT-INF/classes/` and `BOOT-INF/lib/*.jar` bytecode major versions (skipping multi-release `META-INF/` entries) and automatically selects the smallest compatible Microsoft Build of OpenJDK LTS runtime image (`17-ubuntu` for Java <= 17, `21-ubuntu` for Java 18–21, `25-ubuntu` for Java 22–25; rejecting Java 26+), copies `app.jar` and the generated non-root `Dockerfile` into a fresh temporary directory, builds via Docker, and removes the temporary directory. Project `Dockerfile` and `.dockerignore` files are neither read nor modified.

## Datasource Discovery (`internal/springmodel`)

Discovery evaluates classpath properties/YAML, active profiles, imports, and (after provisioning) live Container App environment variables/secrets. Source POM traversal (including contained local `<parent>` POMs) is used before packaging; once a package exists, the packaged JAR's `BOOT-INF` resources and libraries are authoritative. Test-only dependencies are ignored.

| Mode | Required Evidence | Lifecycle Behavior |
| --- | --- | --- |
| **Database-free** (`none`, internal only) | No database runtime dependencies (`JDBC`, `JPA`, `R2DBC`, `Flyway`, `Liquibase`, etc.) and no authored database properties. | Skips PostgreSQL outputs, admin prompts, SQL reconciliation, and database firewall checks; writes no `SPRING_DATABASE_*` variables to `.env` and remains independent of DB-backed services in the same project. |
| **H2** (`h2`) | Positive `jdbc:h2:` URL or H2 runtime dependency without PostgreSQL driver override. If the service also declares PostgreSQL plus Azure Entra JDBC runtime dependencies (`com.azure:azure-identity-extensions` or `spring-cloud-azure-starter-jdbc-postgresql`), pre-provision treats selection as pending (`SelectionPending`) until deployment resolves the active profile; pure H2 never enters PostgreSQL preparation. | Skips PostgreSQL admin prompts and SQL bootstrap; writes `SPRING_DATABASE_PROVISIONED_TYPE=h2`. |
| **PostgreSQL** (`postgresql` / `managedidentity`) | PostgreSQL runtime driver, single `jdbc:postgresql:` URL, `sslmode=verify-full`, and supported Entra managed-identity configuration (no passwords). | Requires Entra User admin inputs in `preprovision`, reconciles non-admin `pgaadauth` role/grants in `postprovision`, and checks access fingerprints in `predeploy`. |

- **Precedence**: (1) `spring.datasource.hikari.jdbc-url` over `spring.datasource.url`, (2) JDBC URL host/port/database over `PGHOST`/`PGPORT`/`PGDBNAME`, (3) JDBC URL query parameters over Hikari driver property maps, and (4) Hikari username/password over generic datasource equivalents.
- **Entra managed identity**: Requires either pgJDBC `AzurePostgresqlAuthenticationPlugin` + `azure.managedIdentityEnabled=true`, or the Spring Azure PostgreSQL JDBC starter (`spring.datasource.azure.passwordless-enabled=true` with `spring.cloud.azure.credential.*` / `spring.datasource.azure.credential.*`). An omitted `azure.clientId` selects the Container App's system-assigned identity; an explicit non-empty `azure.clientId` selects that attached user-assigned identity (an empty or unresolved client ID fails closed).
- **Multi-service & `configserver:`**: Multiple PostgreSQL `springbootapp` services may target distinct databases, roles, and managed identities on the same Flexible Server or on separate Flexible Servers (distinct identities on the same server cannot share one PostgreSQL role login; all servers in an environment share `DATABASE_ADMIN_NAME` / `DATABASE_ADMIN_OBJECT_ID`). `spring.config.import: [optional:]configserver:...` defers during preparation when DB dependencies exist, skips when `spring.cloud.config.enabled=false`, and requires explicit higher-precedence Container App datasource overrides (`url` and `username`) during final verification.

## Deployment Binding & Environment State

`internal/deploy` accepts only the current project and environment's successful root ARM deployment (`azd-project-name` and `azd-env-name` tags) and verifies live Azure resource membership rather than trusting `.env` values alone. Service modules remain project-owned (`service.module` defaults to the service name, resolves to an extensionless path inside `infra.path`, and requires both `<module>.bicep` and canonical `<module>.parameters.json` with `{"value": ...}` entries).

Published container images are persisted in `SERVICE_<KEY>_IMAGE_NAME` during `Publish` and supplied to `<module>.parameters.json` during `Deploy`. Service endpoint outputs (`_URI`, `_URL`, `_ENDPOINT`, `_ENDPOINT_URL`) must use HTTPS on port 443, match the live Container App hostname, and contain no user info, query, or fragment (path preserved).

| Category | Variables / Outputs | Ownership & Purpose |
| --- | --- | --- |
| **Admin inputs (User / CI)** | `DATABASE_ADMIN_NAME`, `DATABASE_ADMIN_OBJECT_ID` | Only inputs ever supplied manually (in `--no-prompt` CI or to choose a different Entra User admin). Environment and process values must agree. |
| **Verified root Bicep outputs** | `AZURE_RESOURCE_GROUP`, `CONTAINER_APP_ENVIRONMENT_ID`, `AZURE_CONTAINER_REGISTRY_ENDPOINT`, `DATABASE_SERVER_ID`, `DATABASE_HOST`, `DATABASE_OUTBOUND_IPS`, `APPLICATION_IDENTITY_ID`, `APPLICATION_IDENTITY_CLIENT_ID`, `APPLICATION_PRINCIPAL_ID`, `SERVICE_<KEY>_IDENTITY_*`, `SERVICE_<KEY>_DATABASE_SERVER_ID`, `SERVICE_<KEY>_DATABASE_HOST`, `SERVICE_<KEY>_DATABASE_OUTBOUND_IPS` | Authored in `infra/main.bicep`; cross-checked against live ARM deployment outputs and resource membership before SQL bootstrap or service deployment. Per-service `SERVICE_<KEY>_DATABASE_*` outputs override global `DATABASE_*` outputs when services target separate PostgreSQL servers. |
| **Extension-owned state** | `SPRING_DATABASE_USER_ACCESS_TENANT_ID`, `SPRING_DATABASE_ACCESS_CONFIGURED`, `SPRING_DATABASE_PROVISIONED_TYPE`, `SPRING_DATABASE_PROVISIONED_ACCESS`, `SERVICE_<KEY>_SPRING_DATABASE_PROVISIONED_ACCESS`, `SERVICE_<KEY>_IMAGE_NAME` | Managed internally across stateless hooks: host-resolved caller token tenant, crash-recovery readiness marker (`pending` -> version receipt), 8-part access drift fingerprints, and published ACR image tag. Do not hand-edit or copy across environments. |

## PostgreSQL Entra Access & Local Bootstrap

### Deferred administrator bindings (`preprovision`)

`azd` initializes the Bicep provider before firing `preprovision`, so fresh environments with required PostgreSQL admin parameters must use these exact deferred bindings in `infra/main.parameters.json` (direct `${DATABASE_ADMIN_*}` bindings remain supported when values are already seeded):

```json
{
  "parameters": {
    "databaseAdministratorName": {
      "value": "${DATABASE_ADMIN_NAME=azd-preprovision-pending}"
    },
    "databaseAdministratorObjectId": {
      "value": "${DATABASE_ADMIN_OBJECT_ID=00000000-0000-0000-0000-000000000000}"
    }
  }
}
```

- **Interactive (`azd up` / `azd provision`)**: Prompts for a missing object ID (defaulting to the signed-in User in the subscription's resource tenant) and a missing principal name. Invalid entries can be corrected; cancellation persists no partial selection.
- **Non-interactive (`--no-prompt`)**: Defaults an absent object ID to the signed-in User and fails fast if `DATABASE_ADMIN_NAME` is missing. Requires an `azd` User login (service principals are unsupported on this path).
- **Tenant & identity isolation**: `LookupTenant` resolves `SPRING_DATABASE_USER_ACCESS_TENANT_ID` for credential acquisition without altering the saved administrator identity; names are validated for format only (no JWT claim decoding, Microsoft Graph lookup, or `az` CLI calls).

### Role permissions & local TLS reconciliation (`postprovision` & `predeploy`)

- **Least-privilege application role**: Creates/verifies an ordinary non-admin `pgaadauth` login mapped to the verified Container App managed identity, granting only database `CONNECT`, `public` schema `USAGE` and `CREATE`, and table/sequence access — never database ownership, `CREATEDB`, `CREATEROLE`, or admin membership. Existing admin-owned or foreign objects fail closed, and the Spring app owns startup schema initialization (for example, `spring.sql.init.mode=always`). This permission set is versioned internally as `app-owned-v2` in the `.env` access fingerprint so future changes trigger re-provisioning.
- **Temporary bootstrap access & cleanup**: Runs locally only in `postprovision` against an already public-enabled Flexible Server over hostname-verified TLS (`search_path=pg_catalog`). Verifies exact Container Apps outbound firewall rules (`aca-<ip>`), writes ownership intent under `.azure/spring-postgres-bootstrap/` with an OS file lock, temporarily opens an owned `0.0.0.0–255.255.255.255` rule (and a uniquely named temporary caller User admin if the caller is not already registered), reconciles SQL roles/grants, closes connections, and deletes both temporary resources under bounded, cancellation-independent contexts before recording readiness.
- **Recovery & `predeploy`**: `SPRING_DATABASE_ACCESS_CONFIGURED` is set to `pending` before bootstrap/recovery and updated with per-service access fingerprints only after ARM absence of temporary resources is verified. A subsequent `azd provision` recovers matching local records before firewall inventory checks (changed or unowned resources fail closed). `predeploy` is read-only — it verifies the readiness marker, access fingerprint, root deployment binding, and runtime firewall rules without acquiring an admin database token or running SQL.

## Security & Fail-Closed Invariants

- **Fail fast offline**: Invalid `azure.yaml` fields, out-of-project paths, missing/invalid Maven wrappers, and conflicting admin env vars fail before Azure login, `.env` writes, or cloud calls.
- **Credential & URL redaction**: All command, ARM, and SQL errors pass through `exterrors.NonDisclosureError` to strip URL user info, query strings (such as SAS tokens), and fragments while preserving `context.Canceled` / `context.DeadlineExceeded` via sentinel-only unwrapping.
- **Least-privilege & ownership boundaries**: The extension never converts private or adopted PostgreSQL servers to public access, never falls back to password authentication or H2 on PostgreSQL errors, and never deletes unowned or modified firewall rules or administrators.

