param(
    [string] $BaseUrl='https://azuresdkartifacts.z5.web.core.windows.net/azd/standalone/release',
    [string] $Version = 'latest',
    [string] $ContainerPrefix = '',
    [string] $AdditionalBuildArgs = '--no-cache',
    [string] $AdditionalRunArgs = '',
    [string] $InstallShScriptUrl = 'https://aka.ms/install-azd.sh',
    [string] $UninstallShScriptUrl = 'https://aka.ms/uninstall-azd.sh'
)
Write-Output "Docker version:"
docker -v

$dockerfiles = Get-ChildItem test/Dockerfile.*
$exitCode = 0
foreach ($dockerfile in $dockerfiles) {
    Write-Output @"
docker build  . ``
    -f $dockerfile ``
    -t azd-test ``
    --build-arg baseUrl="$BaseUrl" ``
    --build-arg version="$Version" ``
    --build-arg prefix="$ContainerPrefix" ``
    --build-arg installShScriptUrl="$InstallShScriptUrl" ``
    --build-arg uninstallShScriptUrl="$UninstallShScriptUrl" ``
    $AdditionalBuildArgs
"@
    & docker build  . `
        -f $dockerfile `
        -t azd-test `
        --build-arg baseUrl="$BaseUrl" `
        --build-arg version="$Version" `
        --build-arg prefix="$ContainerPrefix" `
        --build-arg installShScriptUrl="$InstallShScriptUrl" `
        --build-arg uninstallShScriptUrl="$UninstallShScriptUrl" `
        $AdditionalBuildArgs
    if ($LASTEXITCODE) {
        Write-Error "Could not build for $dockerfile"

        # Build failed. Set exit code to error and move on to build the next
        # test container
        $exitCode = 1
        continue
    }

    Write-Host "docker run --env AZURE_DEV_COLLECT_TELEMETRY=no $AdditionalRunArgs -t azd-test"
    & docker run --env AZURE_DEV_COLLECT_TELEMETRY=no $AdditionalRunArgs -t azd-test

    if ($LASTEXITCODE) {
        Write-Error "Validation run failed for $dockerfile"
        $exitCode = 1
        continue
    }
}

exit $exitCode
