param(
    [ValidateSet('all', '1', '2', '3', '4')]
    [string]$Shard = 'all',
    [ValidateSet(2, 4)]
    [int]$ShardCount = 2
)

$ErrorActionPreference = 'Stop'

# Selecting -ShardCount 2 uses the original package grouping.
$legacy = @('./docbank', './internal/store', './cmd/docbank')
# Seed measured hot packages; distribute the remainder round-robin across all four shards.
$groups = @{
    1 = @($legacy[1], './internal/daemonconn', './internal/kataevidence')
    2 = @($legacy[0], './internal/api')
    3 = @($legacy[2])
    4 = @('./internal/processing')
}
$packages = @('./...')
if ($Shard -ne 'all' -and [int]$Shard -gt $ShardCount) {
    throw "Shard $Shard exceeds shard count $ShardCount"
}
if ($ShardCount -eq 4 -and $Shard -ne 'all') {
    $packages = @($groups[[int]$Shard])
    $seeded = @($groups.Values | ForEach-Object { $_ })
    $skip = @(go list -tags fts5 @seeded)
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    $remaining = @(go list -tags fts5 ./... | Where-Object { $_ -notin $skip })
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    for ($i = [int]$Shard - 1; $i -lt $remaining.Count; $i += 4) {
        $packages += $remaining[$i]
    }
} elseif ($Shard -eq '1') {
    $packages = $legacy
} elseif ($Shard -ne 'all') {
    $skip = @(go list -tags fts5 @legacy)
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    $packages = @(go list -tags fts5 ./... | Where-Object { $_ -notin $skip })
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
}

# Name each gotestsum report after the architecture, shard and call so every
# CI job and every run in this script writes a distinct file.
$goTestArgs = @($args)
$suite = "windows-$(go env GOARCH)-shard-$Shard"
$part = 0
New-Item -ItemType Directory -Force -Path gotestsum | Out-Null
function Invoke-GoTest([string[]]$Packages) {
    $script:part++
    $name = "$suite-part-$script:part"
    go tool gotestsum --format pkgname-and-test-fails --format-icons text `
        --jsonfile "gotestsum/$name.json" `
        --rerun-fails=2 --rerun-fails-report "gotestsum/$name-reruns.txt" `
        --packages ($Packages -join ' ') -- '-shuffle=on' -timeout 30m -tags fts5 @goTestArgs
}

# Git Bash enables backup privileges for its children, which lets reads bypass exclusive file locks.
if ($ShardCount -eq 4 -and $Shard -eq '1') {
    # Kata fixture shutdown checkpoints SQLite within five seconds. Keep it
    # separate from the store suite's concurrent database and filesystem work.
    Invoke-GoTest @('./internal/kataevidence')
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    $packages = @($packages | Where-Object { $_ -ne './internal/kataevidence' })
}
if ($ShardCount -eq 4 -and $Shard -eq '3') {
    # Lifecycle tests spawn daemons with readiness deadlines; give them the runner first.
    Invoke-GoTest @('./cmd/docbank')
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    $packages = @($packages | Where-Object { $_ -ne './cmd/docbank' })
}
Invoke-GoTest $packages
exit $LASTEXITCODE
