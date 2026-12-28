param([Parameter(Mandatory=$true)][string]$Version, [Parameter(Mandatory=$true)][string]$ProductCode)
$ErrorActionPreference = 'Stop'
$stage = Split-Path -Parent $PSScriptRoot
$source = "$stage\source"
$env:JAVA_HOME = 'C:\tools\jdk21'
$env:PATH = "$env:JAVA_HOME\bin;$env:PATH"
$env:GRADLE_USER_HOME = "$stage\gradle"
$wix = 'C:\tools\wix314'
$env:WIX_PATH = $wix
function Invoke-Tool {
    param([string]$Tool, [string[]]$Arguments)
    & $Tool @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Tool failed with exit code $LASTEXITCODE" }
}
Invoke-Tool tar.exe @('-xzf', "$stage\source.tar.gz", '-C', $source)
Set-Location "$source\desktop"
# Keep the application version aligned when building the upgrade-test package.
[IO.File]::WriteAllText("$source\linux\VERSION", "$Version`n")
Invoke-Tool .\gradlew.bat @('--no-daemon', '-Pkotlin.compiler.execution.strategy=in-process', 'createDistributable')
$app = "$source\desktop\build\compose\binaries\main\app\Wayveil"
if (-not (Test-Path "$app\Wayveil.exe")) { throw 'Compose application image is missing.' }
Set-Location $stage
$packaging = "$source\windows\packaging"
Invoke-Tool "$wix\heat.exe" @('dir', $app, '-nologo', '-ag', '-srd', '-sreg', '-scom',
    '-cg', 'DesktopFiles', '-dr', 'INSTALLDIR', '-var', 'var.AppSource', '-t', "$packaging\desktop.xsl", '-out', 'Desktop.wxs')
Invoke-Tool "$wix\candle.exe" @('-nologo', '-arch', 'x64', '-ext', 'WixUtilExtension',
    "-dVersion=$Version", "-dProductCode=$ProductCode", "-dAppSource=$app", "-dSource=$source",
    "-dServiceSource=$stage\service", "-dPackaging=$packaging", "$packaging\Wayveil.wxs", 'Desktop.wxs')
# Validation stays enabled: ICE errors must fail the build, warnings remain in the log.
Invoke-Tool "$wix\light.exe" @('-nologo', '-ext', 'WixUtilExtension', '-out', "Wayveil-$Version-x64.msi", 'Wayveil.wixobj', 'Desktop.wixobj')
