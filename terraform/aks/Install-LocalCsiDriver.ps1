# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string] $SubscriptionId,
    [Parameter(Mandatory)]
    [string] $ResourceGroup,
    [Parameter(Mandatory)]
    [string] $ClusterName,
    [Parameter(Mandatory)]
    [string] $Kubeconfig,
    [Parameter(Mandatory)]
    [string] $ChartVersion,
    [Parameter(Mandatory)]
    [string] $ValuesFile,
    [Parameter(Mandatory)]
    [string] $StorageClassManifest,
    [Parameter(Mandatory)]
    [string] $OwnerLabel
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$release = "local-csi-driver"
$namespace = "local-csi-driver"
$chart = "oci://localcsidriver.azurecr.io/acstor/charts/local-csi-driver"
$csiDriver = "localdisk.csi.acstor.io"

function Invoke-Native {
    param([string] $FilePath, [string[]] $Arguments)

    & $FilePath @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "Command failed with exit code ${LASTEXITCODE}: $FilePath $($Arguments -join ' ')"
    }
}

function Get-NativeOutput {
    param([string] $FilePath, [string[]] $Arguments)

    $output = & $FilePath @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "Command failed with exit code ${LASTEXITCODE}: $FilePath $($Arguments -join ' ')"
    }
    return (@($output) | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }) -join "`n"
}

Invoke-Native az @("aks", "get-credentials", "--admin", "--subscription", $SubscriptionId, "--resource-group", $ResourceGroup, "--name", $ClusterName, "--file", $Kubeconfig, "--overwrite-existing")

$releaseRevisions = Get-NativeOutput kubectl @("get", "secret", "--namespace", $namespace, "--selector", "owner=helm,name=$release", "--output=name")
$ownedRevisions = Get-NativeOutput kubectl @("get", "secret", "--namespace", $namespace, "--selector", "owner=helm,name=$release,$OwnerLabel", "--output=name")
$helmArguments = @($release, $chart, "--version", $ChartVersion, "--namespace", $namespace, "--labels", $OwnerLabel, "--values", $ValuesFile, "--wait", "--timeout", "15m")
$helmVersion = Get-NativeOutput helm @("version", "--template", "{{.Version}}")
if (-not $helmVersion.StartsWith("v3.")) {
    $helmArguments += "--server-side=false"
}

if ($releaseRevisions) {
    if ($ownedRevisions -ne $releaseRevisions) {
        throw "Helm release $namespace/$release was not installed by this module: its revisions lack the label $OwnerLabel. Set local_nvme_enabled = false and reuse that install's StorageClass, or uninstall it first."
    }
    Invoke-Native helm (@("upgrade") + $helmArguments)
}
else {
    $registeredDriver = Get-NativeOutput kubectl @("get", "csidriver", $csiDriver, "--ignore-not-found", "--output=name")
    if ($registeredDriver) {
        throw "CSIDriver $csiDriver is already registered by an install that this module didn't create, for example Azure Container Storage. Only one copy of the driver can run per cluster. Set local_nvme_enabled = false and reuse that install's StorageClass."
    }
    Invoke-Native helm (@("install") + $helmArguments + @("--create-namespace"))
}

Invoke-Native kubectl @("apply", "-f", $StorageClassManifest)
