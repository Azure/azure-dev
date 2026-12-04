#!/usr/bin/env pwsh
# Copyright (c) Microsoft Corporation. All rights reserved.
# Licensed under the MIT License.

#Requires -Version 7.4

<#
.SYNOPSIS
Builds and tests azure.resources from this checkout.
.PARAMETER GenerateOnly
Exports Bicep without Azure sign-in or deployment. Without this switch, the
script deploys before and after export and may incur Azure charges.
#>
param([switch]$GenerateOnly)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

# Build the extension for the host and register the resulting binary in a local source.
function New-LocalExtensionRegistry {
    param([string]$ExtensionDir, [string]$ConfigDir, [string]$Platform, [string]$ExtensionBinary)

    $artifactDir = Join-Path $ConfigDir 'artifacts'
    $extensionVersion = (Get-Content -LiteralPath (Join-Path $ExtensionDir 'version.txt') -Raw).Trim()
    $env:EXTENSION_PLATFORM = $Platform
    $env:EXTENSION_VERSION = $extensionVersion
    $env:OUTPUT_DIR = $artifactDir

    Write-Host 'Building azure.resources...'
    # build.ps1 changes the working directory. Restore it even if the build fails.
    Push-Location -LiteralPath $ExtensionDir
    try {
        & (Join-Path $ExtensionDir 'build.ps1')
    } finally {
        Pop-Location
    }
    $checksum = (Get-FileHash -LiteralPath (Join-Path $artifactDir $ExtensionBinary) -Algorithm SHA256).Hash

    # The local source exercises normal extension installation without a published package.
    # Both capabilities must be listed so azd can provision first and then discover the generator.
    $registryPath = Join-Path $ConfigDir 'registry.json'
    @{
        schemaVersion = '1.0'
        extensions    = @(@{
                id          = 'azure.resources'
                displayName = 'Azure Resources (Local)'
                description = 'Generate and provision Azure resources declared in azure.yaml.'
                namespace   = 'resources'
                versions    = @(@{
                        version      = $extensionVersion
                        capabilities = @('custom-commands', 'metadata', 'provisioning-provider', 'infra-generation-provider')
                        providers    = @(
                            @{name = 'resources'; type = 'provisioning-provider' }
                            @{name = 'resources'; type = 'infra-generation-provider' }
                        )
                        artifacts    = @{
                            $Platform = @{
                                url        = "artifacts/$ExtensionBinary"
                                entryPoint = $ExtensionBinary
                                checksum   = @{algorithm = 'sha256'; value = $checksum.ToLowerInvariant() }
                            }
                        }
                    })
            })
    } | ConvertTo-Json -Depth 10 | Set-Content -LiteralPath $registryPath

    return $registryPath
}

# Seed a mixed project so the export exercises converting one layer without replacing its neighbor.
function New-SmokeProject {
    param([string]$ProjectDir)

    $existingDir = Join-Path $ProjectDir 'infra/existing'
    New-Item -ItemType Directory -Path $existingDir | Out-Null

    @'
# This comment and the existing Bicep layer should survive generation.
name: resources-smoke
infra:
  layers:
    - name: existing
      provider: bicep
      path: infra/existing
      module: main
    - name: data
      provider: resources
      dependsOn: [existing]
      config:
        files:
          type: storage
          containers:
            - uploads
'@ | Set-Content -LiteralPath (Join-Path $ProjectDir 'azure.yaml')

    @'
targetScope = 'subscription'

param environmentName string
param location string

resource fixture 'Microsoft.Resources/resourceGroups@2024-03-01' = {
  name: 'rg-${environmentName}-existing'
  location: location
  tags: {
    'azd-env-name': environmentName
  }
}
'@ | Set-Content -LiteralPath (Join-Path $existingDir 'main.bicep')

    @'
{
  "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentParameters.json#",
  "contentVersion": "1.0.0.0",
  "parameters": {
    "environmentName": { "value": "${AZURE_ENV_NAME}" },
    "location": { "value": "${AZURE_LOCATION}" }
  }
}
'@ | Set-Content -LiteralPath (Join-Path $existingDir 'main.parameters.json')
}

# Let the caller reopen the same project and isolated config without another build or install.
function New-WorkspaceActivationScript {
    param([string]$Workspace)

    $activationScript = Join-Path $Workspace 'env.ps1'
    @'
$env:AZD_CONFIG_DIR = Join-Path $PSScriptRoot 'config'
$env:AZURE_DEV_COLLECT_TELEMETRY = 'no'
$env:AZD_ENVIRONMENT = $null
$env:PATH = (Join-Path $PSScriptRoot 'bin') + [IO.Path]::PathSeparator + $env:PATH
Set-Location -LiteralPath (Join-Path $PSScriptRoot 'project')
'@ | Set-Content -LiteralPath $activationScript

    return $activationScript
}

# Install from the local registry and exercise export, optionally with a deployment on each side.
function Invoke-ResourcesSmokeTest {
    param(
        [string]$Azd,
        [string]$ProjectDir,
        [string]$RegistryPath,
        [string]$ActivationScript,
        [switch]$GenerateOnly
    )

    Push-Location -LiteralPath $ProjectDir
    try {
        & $Azd extension source add --name local-resources --type file --location $RegistryPath --no-prompt
        & $Azd extension install azure.resources --source local-resources --no-prompt
        $environment = "smoke-$(Get-Random -Maximum 1000000000)"
        & $Azd env new $environment --no-prompt

        Write-Host "`nTo inspect the workspace, run in PowerShell:"
        Write-Host "  & '$($ActivationScript.Replace("'", "''"))'"
        # Print cleanup instructions before the first deployment, in case the test fails partway through.
        if (-not $GenerateOnly) {
            Write-Host "`nThis test deploys Azure resources and may incur charges."
            Write-Host "After opening the workspace, clean up with: azd down --environment '$environment'"
            & $Azd auth login
            Write-Host "`nDeploying the storage account through azure.resources..."
            & $Azd up --environment $environment
        }

        Write-Host "`nGenerating Bicep from the resources layer..."
        & $Azd infra generate --environment $environment --no-prompt

        if (-not $GenerateOnly) {
            Write-Host "`nDeploying again from generated Bicep..."
            & $Azd up --environment $environment
        }
    } finally {
        Pop-Location
    }
}

# Build runnable host binaries even if the caller has cross-compilation variables set.
$env:GOWORK = 'off'
$goOS, $goArch = go env GOHOSTOS GOHOSTARCH
if ($goOS -notin 'windows', 'linux', 'darwin') {
    throw "Run this script on Windows, Linux, or macOS (found $goOS)."
}
$env:GOOS = $goOS
$env:GOARCH = $goArch

$extensionDir = $PSScriptRoot
$azdDir = (Resolve-Path -LiteralPath (Join-Path $extensionDir '../..')).Path
$workspace = [IO.Directory]::CreateTempSubdirectory('azd-resources.').FullName
$projectDir = Join-Path $workspace 'project'
$binDir = Join-Path $workspace 'bin'
$suffix = if ($goOS -eq 'windows') { '.exe' } else { '' }
$azd = Join-Path $binDir "azd$suffix"

# Keep extension installs and the selected environment separate from the user's normal azd config.
$env:AZD_CONFIG_DIR = Join-Path $workspace 'config'
$env:AZURE_DEV_COLLECT_TELEMETRY = 'no'
$env:AZD_ENVIRONMENT = $null
$env:PATH = $binDir + [IO.Path]::PathSeparator + $env:PATH

Write-Host "Test workspace: $workspace"
New-Item -ItemType Directory -Path $binDir | Out-Null
Write-Host 'Building azd...'
go -C $azdDir build -mod=readonly -o $azd .
$registryPath = New-LocalExtensionRegistry -ExtensionDir $extensionDir -ConfigDir $env:AZD_CONFIG_DIR `
    -Platform "$goOS/$goArch" -ExtensionBinary "azure-resources-$goOS-$goArch$suffix"
New-SmokeProject -ProjectDir $projectDir
$activationScript = New-WorkspaceActivationScript -Workspace $workspace
Invoke-ResourcesSmokeTest -Azd $azd -ProjectDir $projectDir -RegistryPath $registryPath `
    -ActivationScript $activationScript -GenerateOnly:$GenerateOnly
