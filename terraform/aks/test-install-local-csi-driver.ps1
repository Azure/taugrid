# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$scriptPath = Join-Path $PSScriptRoot "Install-LocalCsiDriver.ps1"
$ownerLabel = "tau.azure.com/managed-by=terraform-aks"
$helmArguments = "local-csi-driver oci://localcsidriver.azurecr.io/acstor/charts/local-csi-driver --version 0.4.1 --namespace local-csi-driver --labels $ownerLabel --values values.yaml --wait --timeout 15m"
$storageClassApply = "kubectl apply -f storage-class.yaml"

function Invoke-InstallerCase {
    param(
        [string] $Name,
        [string[]] $ReleaseRevisions = @(),
        [string[]] $OwnedRevisions = @(),
        [string] $RegisteredDriver = "",
        [string] $HelmVersion = "v3.19.0",
        [string[]] $ExpectedCalls = @()
    )

    $global:installerReleaseRevisions = $ReleaseRevisions
    $global:installerOwnedRevisions = $OwnedRevisions
    $global:installerRegisteredDriver = $RegisteredDriver
    $global:installerOwnerLabel = $ownerLabel
    $global:installerHelmVersion = $HelmVersion
    $global:installerCalls = [System.Collections.Generic.List[string]]::new()
    $global:LASTEXITCODE = 0

    function global:az { $global:LASTEXITCODE = 0 }
    function global:helm {
        param([Parameter(ValueFromRemainingArguments)] [string[]] $Arguments)
        $global:LASTEXITCODE = 0
        if ($Arguments[0] -eq "version") {
            $global:installerHelmVersion
            return
        }
        $global:installerCalls.Add("helm $($Arguments -join ' ')")
    }
    function global:kubectl {
        param([Parameter(ValueFromRemainingArguments)] [string[]] $Arguments)

        $global:LASTEXITCODE = 0
        if ($Arguments[0] -eq "get" -and $Arguments[1] -eq "secret") {
            if (($Arguments -join " ").Contains(",$($global:installerOwnerLabel) ")) {
                $global:installerOwnedRevisions
            }
            else {
                $global:installerReleaseRevisions
            }
            return
        }
        if ($Arguments[0] -eq "get" -and $Arguments[1] -eq "csidriver") {
            $global:installerRegisteredDriver
            return
        }
        if ($Arguments[0] -eq "apply") {
            $global:installerCalls.Add("kubectl $($Arguments -join ' ')")
        }
    }

    try {
        $failed = $false
        try {
            & $scriptPath -SubscriptionId "subscription" -ResourceGroup "resource-group" -ClusterName "cluster" -Kubeconfig "kubeconfig" -ChartVersion "0.4.1" -ValuesFile "values.yaml" -StorageClassManifest "storage-class.yaml" -OwnerLabel $ownerLabel | Out-Null
        }
        catch {
            $failed = $true
        }

        $expectFailure = $ExpectedCalls.Count -eq 0
        if ($failed -ne $expectFailure) {
            throw "${Name}: expected failure=$expectFailure, got failure=$failed."
        }
        $actual = $global:installerCalls -join "`n"
        $expected = $ExpectedCalls -join "`n"
        if ($actual -ne $expected) {
            throw "${Name}: expected calls`n$expected`ngot`n$actual"
        }
    }
    finally {
        Remove-Item Function:\global:az, Function:\global:helm, Function:\global:kubectl -ErrorAction SilentlyContinue
    }
}

$v1 = "secret/sh.helm.release.v1.local-csi-driver.v1"
$v2 = "secret/sh.helm.release.v1.local-csi-driver.v2"
$driver = "csidriver.storage.k8s.io/localdisk.csi.acstor.io"

Invoke-InstallerCase -Name "A fresh cluster must get a new labelled release" -ExpectedCalls @("helm install $helmArguments --create-namespace", $storageClassApply)
Invoke-InstallerCase -Name "A release installed by this module must be upgraded in place" -ReleaseRevisions @($v1, $v2) -OwnedRevisions @($v1, $v2) -RegisteredDriver $driver -ExpectedCalls @("helm upgrade $helmArguments", $storageClassApply)
Invoke-InstallerCase -Name "Helm 4 must upgrade with client-side apply so it doesn't conflict with the driver's webhook certificate" -ReleaseRevisions @($v1, $v2) -OwnedRevisions @($v1, $v2) -RegisteredDriver $driver -HelmVersion "v4.1.1" -ExpectedCalls @("helm upgrade $helmArguments --server-side=false", $storageClassApply)
Invoke-InstallerCase -Name "A failed first install by this module must be retried as an upgrade" -ReleaseRevisions @($v1) -OwnedRevisions @($v1) -ExpectedCalls @("helm upgrade $helmArguments", $storageClassApply)
Invoke-InstallerCase -Name "Another operator's release must not be upgraded while the CSIDriver is absent" -ReleaseRevisions @($v1)
Invoke-InstallerCase -Name "Another operator's release must not be upgraded" -ReleaseRevisions @($v1) -RegisteredDriver $driver
Invoke-InstallerCase -Name "A release with unlabelled revisions must not be upgraded" -ReleaseRevisions @($v1, $v2) -OwnedRevisions @($v2) -RegisteredDriver $driver
Invoke-InstallerCase -Name "A driver registered by another install must not get a second copy" -RegisteredDriver $driver
