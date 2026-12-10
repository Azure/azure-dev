# Design: `azd update` & Channel Management

**Epic**: [#6721](https://github.com/Azure/azure-dev/issues/6721)
**Status**: In Progress (once confirmed with team, will update to Final)
**Decisions**: [#7002](https://github.com/Azure/azure-dev/issues/7002)

---

## Overview

Today, when a new version of `azd` is available, users see a warning message with copy/paste instructions to update manually. This design introduces:

1. **`azd update`** — a command that performs the update for the user
2. **Channel management** — ability to switch between `stable` and `daily` builds

The feature ships as a command currently in Beta. On first use, a notice is displayed. The `azd update` command is always available.

---

## Goals

- Make it easy for users to update `azd` intentionally
- Preserve user control (channel selection, check interval)
- Avoid disruption to CI/CD pipelines
- Respect platform install methods (MSI, Install Scripts, Homebrew, winget, choco)
- Ship safely as a beta feature while gathering feedback

---

## Existing Infrastructure

### Install Method Tracking

azd already tracks how it was installed via `.installed-by.txt` placed alongside the binary:

| Installer | Value | Default Location |
|-----------|-------|------------------|
| Bash script | `install-azd.sh` | `/opt/microsoft/azd/` |
| PowerShell script | `install-azd.ps1` | `C:\Program Files\Azure Dev CLI\` (customizable via `-InstallFolder`) |
| Homebrew | `brew` | Homebrew prefix (e.g., `/usr/local/Cellar/azd/`) |
| Chocolatey | `choco` | `C:\Program Files\Azure Dev CLI\` (via MSI) |
| Winget | `winget` | `C:\Program Files\Azure Dev CLI\` (via MSI) |
| Debian pkg | `deb` | `/opt/microsoft/azd/` |
| RPM pkg | `rpm` | `/opt/microsoft/azd/` |
| MSI | `msi` | `C:\Program Files\Azure Dev CLI\` |

`.installed-by.txt` is always placed in the same directory as the azd binary. At runtime, azd locates itself via `os.Executable()` and reads `.installed-by.txt` from that directory.

**Code**: `cli/azd/pkg/installer/installed_by.go`

### Version Check

- **Endpoint**: `https://aka.ms/azure-dev/versions/cli/latest` — returns latest stable semver (plaintext)
- **Logic**: `main.go` → `fetchLatestVersion()` — async check at startup, cached in `{AZD_CONFIG_DIR or ~/.azd}/update-check.json`
- **Skip**: `AZD_SKIP_UPDATE_CHECK=true` disables the check
- Already shows platform-specific upgrade instructions based on install method

**Current cache format** (`{AZD_CONFIG_DIR or ~/.azd}/update-check.json`):
```json
{"version":"1.23.6","expiresOn":"2026-02-26T01:24:50Z"}
```

**New cache format** (extended for channel + daily support):
```json
{
  "channel": "daily",
  "version": "1.24.0-beta.1-daily.5935787",
  "buildNumber": 5935787,
  "expiresOn": "2026-02-27T08:00:00Z"
}
```

- `channel`: `"stable"` or `"daily"`. Missing field defaults to `"stable"` (backward compatible with existing cache files).
- `buildNumber`: Extracted from the daily version string's `daily.N` suffix. Used to compare daily builds since they share a base semver.
- `expiresOn`: Channel-dependent TTL — defaults to 24h for stable, 4h for daily. Configurable via `azd config set updates.checkIntervalHours <hours>`.

### Build Artifacts

- **Stable**: Published to GitHub Releases + Azure Blob Storage (`release/stable/`, `release/{VERSION}/`) + package managers (brew, winget, choco, apt, dnf)
- **Daily**: Published to Azure Blob Storage only (`release/daily/`), overwritten each build. Archived at `daily/archive/{BuildId}-{CommitSHA}/`
- **Base URL**: `https://azuresdkartifacts.z5.web.core.windows.net/azd/standalone/`

### Versioning Scheme

| State | Version Format | Example |
|-------|---------------|---------|
| Stable release | `X.Y.Z` | `1.23.6` |
| Daily build | `X.Y.Z-beta.1-daily.{BuildId}` | `1.24.0-beta.1-daily.5935787` |

After each stable release, `cli/version.txt` is immediately bumped to the next beta (e.g. `1.24.0-beta.1`). The CI pipeline appends `-daily.{BuildId}` for daily builds, where `BuildId` is the Azure DevOps `$(Build.BuildId)` — a monotonically increasing integer that lets us tell daily builds apart even though they share the same base semver.

### Reusable Existing Patterns

The extension manager (`pkg/extensions/manager.go`) already implements a nearly identical download-verify-install flow. Reuse these existing utilities rather than building new ones:

| Capability | Existing Code | Notes |
|-----------|---------------|-------|
| **HTTP download + progress** | `pkg/input/progress_log.go`, `pkg/async/progress.go` | Terminal-based progress display |
| **Checksum verification** | `pkg/extensions/manager.go` → `validateChecksum()` | Supports SHA256/SHA512 |
| **Staging + temp file mgmt** | `pkg/extensions/manager.go` → `downloadFromRemote()` | Downloads to `os.TempDir()`, cleanup via `defer os.Remove()` |
| **Shelling out to tools** | `pkg/exec/command_runner.go` → `CommandRunner` interface | Wraps `os/exec` with context support, I/O routing |
| **Config nested keys** | `pkg/config/config.go` → `Get(path)`, `GetString(path)` | Dotted path traversal (e.g., `updates.channel`) |
| **Hidden commands** | `cmd/build.go`, `cmd/auth_token.go` | `Hidden: true` on `cobra.Command` |
| **Semver comparison** | `blang/semver/v4` (main.go), `Masterminds/semver/v3` (extensions) | Already used for version check |
| **User confirmation** | `pkg/ux/confirm.go` → `NewConfirm()` | Standard `[y/N]` prompt pattern |
| **Binary self-location** | `pkg/installer/installed_by.go` → `os.Executable()` | Resolves symlinks, finds install dir |
| **Background goroutine** | `main.go` → `fetchLatestVersion()` | Non-blocking startup check pattern |
| **CI detection** | `internal/tracing/resource/ci.go` → `IsRunningOnCI()` | Detects GitHub Actions, Azure Pipelines, Jenkins, etc. |

---

## Design

### 1. Configuration

Two config keys via `azd config`:

```bash
azd config set updates.channel daily     # "stable" (default) or "daily"
azd config set updates.checkIntervalHours 4
```

Channel is set via `azd update --channel <stable|daily>` (which persists the choice to `updates.channel` config). Default channel is `stable`.

### 2. Daily Build Version Tracking

**Problem**: Daily builds share a base semver (e.g., `1.24.0-beta.1`), so version comparison alone can't tell if a newer daily exists.

**Solution**: The CI pipeline publishes a `version.txt` to `release/daily/` containing the full daily version string:

```
1.24.0-beta.1-daily.5935787
```

This is the same version string baked into the binary at build time. The build number (`5935787`) is the Azure DevOps `$(Build.BuildId)` — monotonically increasing, so a higher number always means a newer build.

**Pipeline change**: Add a step in the daily publish pipeline (`Publish_Continuous_Deployment`) to write `$(CLI_VERSION)` to `version.txt` and upload alongside the binaries.

**Client comparison**: Parse the build number from the `daily.N` suffix. Compare local build number (from the running binary's version string) against remote — higher number means update available.

**Cache format** (`{AZD_CONFIG_DIR or ~/.azd}/update-check.json`):
```json
{
  "channel": "daily",
  "version": "1.24.0-beta.1-daily.5935787",
  "buildNumber": 5935787,
  "expiresOn": "2026-02-27T08:00:00Z"
}
```

### 3. `azd update` Command

A new command (initially hidden) that updates the azd binary.

**Usage**:
```bash
azd update                                        # Update to latest version on current channel
azd update --channel daily                        # Switch channel to daily and update now
azd update --channel stable                       # Switch channel to stable and update now
azd update --check-interval-hours 4               # Override check interval
```

Flags can be combined: `azd update --channel daily --check-interval-hours 2`

**Defaults**:

| Flag | Config Key | Default | Values |
|------|-----------|---------|--------|
| `--channel` | `updates.channel` | `stable` | `stable`, `daily` |
| `--check-interval-hours` | `updates.checkIntervalHours` | `24` (stable), `4` (daily) | Any positive integer |

All flags persist their values to config, which can also be set directly via `azd config set`.

**Update strategy based on install method**:

| Install Method | Strategy |
|----------------|----------|
| `brew` | Homebrew cask: trust azd's source (`brew trust azure/azd`), then `brew install/upgrade --cask azure/azd/azd` (stable) or `azure/azd/azd@daily` (daily). Handles channel switching by uninstalling the current formula or cask and installing the target. |
| `winget` | Move the running executable aside, leave an unlocked safety copy, then run `winget upgrade Microsoft.Azd`. |
| `choco` | Shell out: `choco upgrade azd` |
| `install-azd.ps1`, `msi` (Windows per-user) | Shell out: `install-azd.ps1` with backup/restore of running executable, pinned to the resolved version on stable |
| MSI registered for all users, including script installs | Require an elevated terminal and a stable x64 installation. Download and verify the pinned stable MSI, then run it with `ALLUSERS=1` and the existing installation directory. |
| `install-azd.sh` (Linux/macOS) | Shell out: `install-azd.sh` with version (pinned on stable) and install folder arguments |
| `deb`, `rpm` | Direct binary download + replace, pinned to the resolved version on stable |

> **Note**: Linux `deb`/`rpm` packages are standalone files from GitHub Releases — there is no managed apt/dnf repository. These users are treated the same as script-installed users for update purposes.

#### Update Flow

```
1. Check current channel config (stable or daily)
2. Fetch remote version info (always fresh — ignores cache for manual update)
   - Stable: GET https://aka.ms/azure-dev/versions/cli/latest
   - Daily: GET release/daily/version.txt (full version string, e.g. 1.24.0-beta.1-daily.5935787)
3. Compare with local version
   - Stable: semver comparison (blang/semver)
   - Daily: build number comparison (extracted from the daily.N suffix)
4. If no update available → "You're up to date"
5. Dispatch to the appropriate update method based on install type (see below),
   passing the resolved version so the install is pinned to it (see Version pinning)
```

#### Version Pinning

Stable installs that azd performs itself download the **exact version resolved in step 2**
(`release/{VERSION}/`) instead of the rolling `release/stable/` folder.

The rolling folder and the version marker azd reads are published by separate steps of the
release pipeline, so `release/stable/` can hold a newer build than
`https://aka.ms/azure-dev/versions/cli/latest` advertises. Installing "whatever is in the
channel folder" then delivers a different version than the one reported to the user —
see [#9145](https://github.com/Azure/azure-dev/issues/9145). Per-version folders are
immutable, so pinning makes the advertised version and the installed version identical by
construction.

Exceptions:

- **Daily** keeps using the rolling `release/daily/` folder — per-version daily archives live
  outside the release folder the install scripts download from, so there is nothing to pin
  to. Because another daily publish can advance that folder between the check and the
  download, azd does not name a version for daily either ("Updating azd (daily)").
- **Package managers** (`brew`, `winget`, `choco`) cannot be pinned — the package manager
  decides which version it makes available. For these installs azd does not name a version
  in its progress or success messages ("Updating azd via winget (stable)", "Updated azd!"),
  and directs the user to `azd version` to confirm.

A version is reported only when the install is pinned to it — see
`update.CanPinVersion(installedBy, channel)`, which requires both a self-managed install and
the stable channel.

**Code**: `pkg/update/manager.go` → `VersionInfo.installVersion()`, `VersionInfo.validate()`,
`buildDownloadURL()`

`Manager.Update` takes the `*VersionInfo` returned by `CheckForUpdate` rather than a
channel, so an install can only ever target the version that was actually resolved and
reported. `Manager.Update` and `Manager.StageUpdate` reject a stable target that carries no
version, and any target whose channel is neither `stable` nor `daily`: falling back to the
rolling `release/stable/` folder would silently reintroduce the drift pinning exists to
prevent, so the update fails instead of installing a version other than the one reported.

#### Windows update flow

Winget updates use the existing installation lock and executable backup helpers before starting the package manager. The backup stays in the installation directory to preserve its volume and inherited ACL. This prevents MSI Restart Manager from interrupting the running updater and leaving spinner artifacts during an otherwise successful installation. If backup creation fails with a permission error in an unelevated terminal, azd directs the user to run it as administrator. Successful updates clean up the backup after azd exits. Winget's no-applicable-upgrade result (`0x8A15002B`) also cleans up the backup because installation never started, but still returns the original error.

Other failures, including cancellation, retain the backup rather than overwriting a potentially committed or still-running installation. The backup provides temporary executable access only; copying it back does not restore MSI registration or PATH. Once the installer finishes and azd exits, users should reinstall through winget in the original scope and directory if azd is missing or unavailable in a new terminal. Machine-wide installs require an administrator terminal and `--scope machine`; per-user installs use `--scope user`. Confirm `azd version` works in a new terminal after recovery before removing the backup directory.

Windows updates preserve MSI ownership. The default per-user installation continues to use the official PowerShell install script. Machine-wide installations use the signed MSI directly.

```
1. Resolve installation scope
   - Match the running executable directory against the MSI-written HKLM\SOFTWARE\Microsoft\Azure Dev CLI\InstallDir value in the executable architecture's registry view.
   - Otherwise accept the default per-user location, %LOCALAPPDATA%\Programs\Azure Dev CLI.
   - Reject other locations with guidance to use the original installer.
2. For a machine installation, require an elevated terminal and stable-to-stable updates
   - No automatic UAC prompt; x64 is the only published release MSI architecture.
   - Preserve custom machine installation directories.
3. Lock the installation against concurrent azd updates
   - Machine updates download the pinned MSI into the installation directory and verify its Authenticode signature before modifying azd.exe.
   - Installer inputs inherit the installation directory's ACL rather than using a user-writable temporary directory.
4. Backup running executable (rename + safety copy)
   - Machine backups stay on the install volume and inherit the installation directory's ACL.
   - Per-user backups use the user's temporary directory.
   - Copy the backup back as an unlocked safety net at the original path
   - Restore the original executable if the installer fails. Existing release MSIs can remove the old product before the new installation's rollback transaction, so restoring the executable alone does not restore machine registration or PATH.
   - Machine installer failures include guidance to reinstall the stable MSI with ALLUSERS=1 and the existing INSTALLDIR.
5. Run the installer
   - Machine: msiexec /i <pinned-MSI> /qn /norestart ALLUSERS=1 INSTALLDIR=<existing-directory>, with verbose logging and automatic application shutdown disabled.
   - The native Windows command line quotes the INSTALLDIR value, rather than the entire property assignment, because msiexec does not use Go's default argument parsing.
   - Per-user: install-azd.ps1 with channel-specific arguments.
   - Stable: `-Version '<resolved-version>'` (pinned, see Version Pinning); daily: `-Version 'daily'`
   - Script handles MSI download, verification, and installation
6. Verify the binary was actually replaced (SHA-256 hash comparison pre vs post)
   - If verification fails after a machine MSI transaction succeeds, retain the installed state, original backup, and MSI log. Report repair guidance instead of restoring only the binary.
   - Per-user script failures retain their existing executable restore behavior.
   - Machine MSI exit code 3010 is a successful installation requiring a Windows restart. Do not restore the old binary or claim that the new version is already active.
7. Clean up backups without scheduling reboot-time file operations
   - A separate system PowerShell process retries locked backup cleanup for up to one minute, so it can finish after azd exits.
   - Cleanup deletes only the backup executable and its empty directory. If retries are exhausted, retain the backup directory and write cleanup.log there.
   - If policy prevents starting the cleanup process, print manual cleanup guidance.
   - Retain and report MSI logs on failures or when a restart is required.
```

#### Linux/macOS Update Flow (via `install-azd.sh`)

For script-based installs (`install-azd.sh`) on Linux/macOS:

```
1. Download install-azd.sh to a temp directory with restrictive permissions (0700)
2. Make the script executable (0500)
3. Run: bash install-azd.sh --version <resolved-version|daily> --install-folder <current-install-dir> --symlink-folder ""
   - Stable passes the exact version resolved by the check (see Version Pinning); daily passes "daily"
   - The script handles download, checksum verification, and binary placement
   - Passes through stdin/stdout for sudo prompts if elevation is needed
4. Done — new version takes effect on next invocation
```

#### Homebrew Update Flow (via cask)

Homebrew updates use cask operations for both stable and daily channels:

```
1. Check which cask is currently installed via `brew list --cask`
   - `azd` = stable cask, `azd@daily` = daily cask
2. Trust azd's Homebrew source so the cask operations below aren't blocked:
   run `brew trust azure/azd`.
   - `azure/azd` is azd's own source — the Homebrew tap name for
     `github.com/Azure/homebrew-azd`, which publishes the `azd` (stable) and `azd@daily` casks.
   - Homebrew treats third-party sources as untrusted and refuses to load their casks until trusted, which would otherwise block install upgrade, and even uninstall. Trusting the source unblocks the cask install/upgrade that follows.
3. If no cask installed (formula or other install) → uninstall and reinstall as correct cask
4. If switching channels → uninstall current cask, install target cask
   - daily→stable: `brew uninstall --cask azd@daily` then `brew install --cask azure/azd/azd`
   - stable→daily: `brew uninstall --cask azd` then `brew install --cask azure/azd/azd@daily`
5. If same channel → `brew upgrade --cask azure/azd/azd` (or `azure/azd/azd@daily`)
```

#### Elevation Handling

| Location | Needs Elevation | Update Method |
|----------|----------------|---------------|
| `/opt/microsoft/azd/` (Linux script) | Yes — handled by `install-azd.sh` via `sudo` | Install script |
| `%LOCALAPPDATA%\Programs\Azure Dev CLI\` (Windows MSI) | No — per-user install | `install-azd.ps1` |
| MSI-registered machine directory, including custom paths | Already elevated terminal required | Signed stable x64 MSI, preserving `ALLUSERS=1` and `INSTALLDIR` |
| Homebrew prefix | No — user-writable | `brew install/upgrade --cask` |

**Windows**: The default per-user MSI install does not require elevation. Stable x64 machine installations can update from an already elevated terminal. Machine scope is determined from the MSI-written HKLM registration, not from a `Program Files` path heuristic. The updater does not request UAC elevation or switch machine installations between channels. Unregistered custom locations still require their original installer.

**macOS/Linux (brew)**: Homebrew manages its own assets. Channel switching is fully supported via cask uninstall/install operations.

**macOS/Linux (script)**: The install script handles elevation internally. azd passes through stdin/stdout via `CommandRunner` (`pkg/exec/command_runner.go`) so the user sees the standard OS password prompt when `sudo` is needed.

**CI/Non-Interactive Detection**: The startup version check is skipped in CI/CD environments. Uses `resource.IsRunningOnCI()` (supports GitHub Actions, Azure Pipelines, Jenkins, GitLab CI, CircleCI, etc.) and `AZD_SKIP_UPDATE_CHECK`.

Skip update check when:
- `resource.IsRunningOnCI()` returns true
- `AZD_SKIP_UPDATE_CHECK=true`

> **Note on auto-update**: Background download and auto-apply (stage in background, apply on next startup) is deferred to a future iteration. Currently, users must run `azd update` manually. See [#7002 decision](https://github.com/Azure/azure-dev/issues/7002#issuecomment-4114386136).

### 5. Channel Switching

#### Same Install Method (Script/MSI)

For per-user MSI installations and script installations on Linux/macOS, switching channels changes the download source. Machine-wide Windows installations support only stable-to-stable updates and require the MSI installer for channel changes.

```bash
azd update --channel daily
# Persists channel config and updates from release/daily/ instead of release/stable/
```

**Channel switch confirmation** (any direction — daily↔stable):
```
? Switch from daily channel (1.24.0-beta.1-daily.5935787) to stable channel (1.23.6)? [Y/n]
```

If the user declines, the command prints "Channel switch cancelled." (no SUCCESS banner) and exits without modifying config or downloading anything. The channel config is only persisted after a successful update. If the update succeeds but the channel config save fails, a warning is shown with a remediation command (`azd config set updates.channel <channel>`) — the update itself is not rolled back.

#### Cross Install Method

Switching between a package manager and direct installs is **not supported** via `azd update`. Users must manually uninstall and reinstall:

| Scenario | Guidance |
|----------|----------|
| Package manager → daily | Show: "Daily builds aren't available via {winget/choco}. Uninstall with `{uninstall command}`, then install daily with the platform-appropriate daily install command (`install-azd.ps1` on Windows, `install-azd.sh` on Linux/macOS)" |
| Script/daily → package manager | Show: "To switch to {brew/winget/choco}, first uninstall the current version, then install via your package manager." |

This avoids the silent symlink overwrite problem that exists today with conflicting install methods.

**Homebrew users**: Channel switching between stable and daily is fully supported via cask operations (see Homebrew Update Flow above). Homebrew is not treated as an external package manager — azd handles cask operations directly.

**Package manager users on stable**: `azd update` delegates to the package manager. No channel switching complexity — daily isn't available through package managers.

### 6. `azd version` Output

When the update feature is enabled, `azd version` shows the channel:

```
azd version 1.23.6 (commit abc1234) (stable)
```

```
azd version 1.24.0-beta.1-daily.5935787 (commit abc1234) (daily)
```

The channel suffix is derived from the running binary's version string (presence of `daily.` pattern), not the configured channel. This means the output always reflects what the binary actually is.

### 7. Telemetry

Uses the existing azd telemetry infrastructure (OpenTelemetry). New telemetry fields tracked on every update operation:

| Field | Description |
|-------|-------------|
| `update.from_version` | Version before update |
| `update.to_version` | Target version |
| `update.channel` | `stable` or `daily` |
| `update.method` | How the update was performed (e.g. `brew`, `direct`, `winget`) |
| `update.result` | Result code (see below) |

**Result/Error Codes**:

| Code | Meaning |
|------|---------|
| `update.success` | Update completed successfully |
| `update.alreadyUpToDate` | No update available, already on latest |
| `update.downloadFailed` | Failed to download binary from remote |
| `update.checksumMismatch` | Downloaded binary failed integrity verification |
| `update.signatureInvalid` | Code signature verification failed |
| `update.elevationRequired` | Update requires elevation and user declined |
| `update.elevationFailed` | Elevation prompt (sudo/UAC) failed |
| `update.replaceFailed` | Failed to replace binary at install location |
| `update.packageManagerFailed` | Package manager command (brew/winget/choco) failed |
| `update.versionCheckFailed` | Failed to fetch remote version info |
| `update.unsupportedInstallMethod` | Unknown or unsupported install method |
| `update.channelSwitchDowngrade` | User declined when switching channels |
| `update.skippedCI` | Skipped due to CI/non-interactive environment |
| `update.nonStandardInstall` | Non-standard install location detected |
| `update.configFailed` | Failed to read or persist user config |
| `update.invalidInput` | Invalid flag value (e.g., unrecognized channel) |

These codes are integrated into azd's `MapError` pipeline, so update failures show up properly in telemetry dashboards alongside other command errors.

### 8. Feature Stage (Beta)

The update command is listed as **Beta** in [`feature-stages.md`](../feature-stages.md).

- `azd update` works without needing any config toggle.
- On first use, when no `updates.*` configuration exists, a notice is displayed and a default channel is persisted so the notice only appears once.

### 9. Update Banner Suppression

The startup "out of date" warning banner is suppressed during `azd update` (stale version is in-process and about to be replaced) and `azd config` (user is managing settings — showing a warning alongside config changes is noise). This is handled by `suppressUpdateBanner()` in `main.go`.

---
