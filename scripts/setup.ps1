# 在 Windows 上生成一次部署凭据，可以重复运行以检查备份挂载目录。
param(
    [string]$BackupDir = 'D:/Backup'
)
$ErrorActionPreference = 'Stop'
$project = Split-Path -Parent $PSScriptRoot
$envFile = Join-Path $project '.env'

function New-BackupRandom {
    param([int]$Length = 32, [switch]$Base64)
    $bytes = New-Object byte[] $Length
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $rng.GetBytes($bytes)
    } finally {
        $rng.Dispose()
    }
    if ($Base64) {
        return [Convert]::ToBase64String($bytes)
    }
    return [BitConverter]::ToString($bytes).Replace('-', '').ToLowerInvariant()
}

# 保留已经初始化的 MySQL 密码和加密密钥。
if (Test-Path -LiteralPath $envFile) {
    $current = Get-Content -LiteralPath $envFile | Where-Object { $_ -match '^BACKUP_DIR=' } | Select-Object -First 1
    if ($current) { $BackupDir = $current.Substring(11).Trim().Trim("'").Trim('"') }
    if (!(Test-Path -LiteralPath $BackupDir)) {
        New-Item -ItemType Directory -Force -Path $BackupDir | Out-Null
    }
    Write-Host "沿用已有 .env 和归档目录 $BackupDir"
    exit 0
}
if ($BackupDir -notmatch '^[A-Za-z]:[\\/]' -or $BackupDir -match "['`r`n]") {
    throw 'BackupDir 需要使用 D:/Backup 形式的 Windows 绝对路径'
}
$BackupDir = $BackupDir.Replace('\', '/')
New-Item -ItemType Directory -Force -Path $BackupDir | Out-Null
$settings = @(
    "BACKUP_DIR='$BackupDir'",
    'BIND_HOST=127.0.0.1',
    'READER_HOST=127.0.0.1',
    'ADMIN_USER=admin',
    "ADMIN_PASSWORD=$(New-BackupRandom -Length 16)",
    "APP_DB_PASSWORD=$(New-BackupRandom)",
    "METADATA_ROOT_PASSWORD=$(New-BackupRandom)",
    "REPLICA_ROOT_PASSWORD=$(New-BackupRandom)",
    "READER_PASSWORD=$(New-BackupRandom -Length 16)",
    "BACKUP_KEY=$(New-BackupRandom -Base64)"
)
[IO.File]::WriteAllLines($envFile, [string[]]$settings, [Text.UTF8Encoding]::new($false))
Write-Host "已生成 .env。归档目录 $BackupDir"
