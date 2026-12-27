# reg.exe on a test's computer laid out as a Windows account: the two forms ur runs, of the account's own registry
# (hive.ps1), with Windows' words and exit codes. The computer's record of what ran is its log.
$ErrorActionPreference = 'Stop'
. /usr/lib/computer/hive.ps1

function Stop-Reg([string]$Words) {
    [Console]::Error.WriteLine("ERROR: $Words")
    exit 1
}

$verb, $name, $rest = $args
$path = ConvertTo-HivePath $name
if ($null -eq $path) { Stop-Reg 'Access is denied.' }
switch ("$verb $rest") {
    { $_ -cmatch '^add /ve /t REG_SZ /d .+ /f$' } {
        $keys = Read-Hive
        if (!$keys.ContainsKey($path)) { $keys[$path] = @{} }
        $keys[$path][''] = @{ kind = 'String'; data = $rest[4] }
        Write-Hive $keys
    }
    { $_ -cmatch '^delete /f$' } {
        if (!(Remove-HiveKey $path)) { Stop-Reg 'The system was unable to find the specified registry key or value.' }
    }
    default { Stop-Reg "Invalid syntax: this computer's reg has no $args" }
}
'The operation completed successfully.'
