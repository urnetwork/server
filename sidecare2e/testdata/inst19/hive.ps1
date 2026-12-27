# The registry of a Windows account on a test's computer (package computer's Windows): HKEY_CURRENT_USER alone, kept in
# the home folder's NTUSER.DAT as Windows keeps it, in JSON: each key's path with its values, a value with its kind and
# its data as it was stored. reg.ps1 and profile.ps1 answer from it. A name's case does not count, as in Windows.

# Global, since in a script file that calls these functions $script: is that file's own scope.
$global:HiveFile = Join-Path $HOME 'NTUSER.DAT'

function Read-Hive {
    $keys = @{}
    if (!(Test-Path -LiteralPath $global:HiveFile)) { return $keys }
    foreach ($key in (Get-Content -Raw -LiteralPath $global:HiveFile | ConvertFrom-Json -AsHashtable).GetEnumerator()) {
        $values = @{}
        foreach ($value in $key.Value.GetEnumerator()) { $values[$value.Key] = $value.Value }
        $keys[$key.Key] = $values
    }
    return $keys
}

function Write-Hive($Keys) {
    $sorted = [ordered]@{}
    foreach ($name in ($Keys.Keys | Sort-Object)) { $sorted[$name] = $Keys[$name] }
    [IO.File]::WriteAllText($global:HiveFile, (ConvertTo-Json -Depth 4 -InputObject $sorted) + "`n")
}

# A key's path below HKEY_CURRENT_USER, from any way to write it; $null for one of another root, which nobody's own
# account may change.
function ConvertTo-HivePath([string]$Path) {
    $path = $Path.Replace('/', '\').TrimEnd('\')
    if ($path -notmatch '^(HKCU:?|HKEY_CURRENT_USER)(\\(?<rest>.+))?$') { return $null }
    return [string]$Matches['rest']
}

# Whether a key is there: one with values of its own, or one above it.
function Test-HiveKey([string]$Path) {
    if ($Path -eq '') { return $true }
    foreach ($name in (Read-Hive).Keys) {
        if ($name -eq $Path -or $name.StartsWith("$Path\", [StringComparison]::OrdinalIgnoreCase)) { return $true }
    }
    return $false
}

# Removes a key with all below it, and answers whether it was there.
function Remove-HiveKey([string]$Path) {
    $keys = Read-Hive
    $gone = @($keys.Keys | Where-Object { $_ -eq $Path -or $_.StartsWith("$Path\", [StringComparison]::OrdinalIgnoreCase) })
    foreach ($name in $gone) { $keys.Remove($name) }
    if ($gone.Count -gt 0) {
        # what was above it stays, with no values
        $above = Split-HivePath $Path
        while ($above -ne '' -and !$keys.ContainsKey($above)) { $keys[$above] = @{}; $above = Split-HivePath $above }
        Write-Hive $keys
    }
    return $gone.Count -gt 0
}

function Split-HivePath([string]$Path) {
    $at = $Path.LastIndexOf('\')
    if ($at -lt 0) { return '' }
    return $Path.Substring(0, $at)
}
