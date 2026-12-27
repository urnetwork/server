# Windows as uninstall.ps1 asks it, for the PowerShell of a test's computer laid out as a Windows account (package
# computer's Windows): the person's profile, which PowerShell reads before it reads the script, so the script under test
# is the one ur.io serves, byte for byte. What PowerShell has on Windows and not here, in the script's own words for it:
#
#	Get-AuthenticodeSignature    reads the signature at a file's end, which the test's release has in each .exe
#	                             (inst19Sign): the SHA-256 of all before it, and the signer
#	[Microsoft.Win32.Registry]   the account's own registry (hive.ps1), and HKCU: with the cmdlets of any drive
#	Add-Type                     of a class that calls user32.dll: compiled as it is, to hold that it compiles, and then
#	                             with a body that keeps the call, since there is no user32.dll to answer it
#
# Each signature read and each read, write and removal in the registry is a line of windows.log in the session's folder.
. /usr/lib/computer/hive.ps1

function global:Write-Asked([string]$Words) { [IO.File]::AppendAllText("$env:XDG_RUNTIME_DIR/windows.log", "$Words`n") }

function global:Get-AuthenticodeSignature {
    [CmdletBinding()]
    param([Parameter(Mandatory)][string]$LiteralPath)
    $signature = [pscustomobject]@{ Path = $LiteralPath; Status = [System.Management.Automation.SignatureStatus]::NotSigned; SignerCertificate = $null }
    $file = [IO.File]::OpenRead($LiteralPath)
    try {
        $tail = [byte[]]::new([Math]::Min(512, $file.Length))
        [void]$file.Seek(-$tail.Length, [IO.SeekOrigin]::End)
        $file.ReadExactly($tail, 0, $tail.Length)
        $words = [Text.Encoding]::Latin1.GetString($tail)
        if ($words -cmatch '(?s)\nauthenticode ([0-9a-f]{64}) ([^\n]+)\n$') {
            $sum, $subject = $Matches[1], $Matches[2]
            $left = $file.Length - $Matches[0].Length
            [void]$file.Seek(0, [IO.SeekOrigin]::Begin)
            $digest = [Security.Cryptography.IncrementalHash]::CreateHash('SHA256')
            $piece = [byte[]]::new(4MB)
            while ($left -gt 0) {
                $count = $file.Read($piece, 0, [Math]::Min($piece.Length, $left))
                $digest.AppendData($piece, 0, $count)
                $left -= $count
            }
            $signature.SignerCertificate = [pscustomobject]@{ Subject = $subject }
            $signature.Status = if ([Convert]::ToHexString($digest.GetHashAndReset()) -eq $sum) { 'Valid' } else { 'HashMismatch' }
        }
    } finally { $file.Dispose() }
    Write-Asked "authenticode $LiteralPath $($signature.Status)"
    return $signature
}

# A key of the account's registry, with the calls of .NET's RegistryKey that the script makes.
class AccountKey {
    hidden [string]$Below
    hidden [bool]$Writable
    AccountKey([string]$below, [bool]$writable) { $this.Below = $below; $this.Writable = $writable }

    [AccountKey] OpenSubKey([string]$name, [bool]$writable) {
        $path = "$($this.Below)\$name".Trim('\')
        Write-Asked "registry open $path $(if ($writable) { 'to write' } else { 'to read' })"
        if (!(Test-HiveKey $path)) { return $null }
        return [AccountKey]::new($path, $writable)
    }
    [object] GetValue([string]$name) { return $this.GetValue($name, $null, [Microsoft.Win32.RegistryValueOptions]::None) }
    [object] GetValue([string]$name, [object]$missing, [Microsoft.Win32.RegistryValueOptions]$options) {
        Write-Asked "registry read $($this.Below) [$name] $options"
        $values = (Read-Hive)[$this.Below]
        if (!$values -or !$values.ContainsKey($name)) { return $missing }
        if ($values[$name].kind -eq 'ExpandString' -and $options -eq 'None') { return [Environment]::ExpandEnvironmentVariables($values[$name].data) }
        return $values[$name].data
    }
    [void] SetValue([string]$name, [object]$value, [Microsoft.Win32.RegistryValueKind]$kind) {
        Write-Asked "registry write $($this.Below) [$name] $kind $value"
        if (!$this.Writable) { throw [UnauthorizedAccessException]::new('Cannot write to the registry key.') }
        $keys = Read-Hive
        if (!$keys.ContainsKey($this.Below)) { $keys[$this.Below] = @{} }
        $keys[$this.Below][$name] = @{ kind = [string]$kind; data = [string]$value }
        Write-Hive $keys
    }
    [void] Dispose() { }
}
class AccountRegistry { static [AccountKey]$CurrentUser = [AccountKey]::new('', $true) }

# As text of its own, since a class that names AccountKey and its base by a short name is read after both are there.
Invoke-Expression @'
using namespace System.Management.Automation
using namespace System.Management.Automation.Provider

# The drive HKCU:, for Test-Path, Get-Item and Remove-Item.
[CmdletProvider('Registry', [ProviderCapabilities]::ShouldProcess)]
class AccountDrive : NavigationCmdletProvider {
    [bool] IsValidPath([string]$path) { return $true }
    [bool] IsItemContainer([string]$path) { return $true }
    [bool] ItemExists([string]$path) { return Test-HiveKey (ConvertTo-HivePath $path) }
    [bool] HasChildItems([string]$path) {
        $path = ConvertTo-HivePath $path
        return @((Read-Hive).Keys | Where-Object { $_.StartsWith("$path\", [StringComparison]::OrdinalIgnoreCase) }).Count -gt 0
    }
    [void] GetItem([string]$path) { $this.WriteItemObject([AccountKey]::new((ConvertTo-HivePath $path), $false), $path, $true) }
    [void] RemoveItem([string]$path, [bool]$recurse) {
        $path = ConvertTo-HivePath $path
        Write-Asked "registry remove $path"
        [void](Remove-HiveKey $path)
    }
}
Import-Module -Global -Assembly ([AccountDrive].Assembly)
'@
[void](New-PSDrive -Name HKCU -PSProvider Registry -Root HKEY_CURRENT_USER -Scope Global)
[psobject].Assembly.GetType('System.Management.Automation.TypeAccelerators')::Add('Microsoft.Win32.Registry', [AccountRegistry])

function global:Add-Type {
    [CmdletBinding()]
    param([string]$TypeDefinition, [string[]]$AssemblyName, [string[]]$Path, [switch]$PassThru)
    if (!$TypeDefinition.Contains('"user32.dll"')) { return Microsoft.PowerShell.Utility\Add-Type @PSBoundParameters }
    $call = '(?s)\[DllImport\("user32\.dll"[^\]]*\]\s*public static extern IntPtr SendMessageTimeout\((.*?)\);'
    if ($TypeDefinition -cnotmatch $call) { throw "this computer's user32.dll has no other call than SendMessageTimeout" }
    Microsoft.PowerShell.Utility\Add-Type -TypeDefinition ($TypeDefinition -creplace 'class (\w+)', 'class ${1}AsWritten')
    $body = 'public static IntPtr SendMessageTimeout($1) { System.IO.File.AppendAllText(System.Environment.GetEnvironmentVariable("XDG_RUNTIME_DIR") + "/windows.log", ' +
        'string.Format("broadcast {0} {1} {2} {3} {4} {5}\n", window, message, wParam, text, flags, timeout)); result = UIntPtr.Zero; return new IntPtr(1); }'
    Microsoft.PowerShell.Utility\Add-Type -TypeDefinition ($TypeDefinition -creplace $call, $body)
}
