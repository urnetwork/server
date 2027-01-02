# schtasks.exe on a test's computer laid out as a Windows account: the forms ur and uninstall.ps1 run, with Windows'
# words and exit codes. The computer's record of what ran is its log. A task is a file below the session's tasks folder
# by its path, holding its command line, and beside one that runs is its process in <task>.pid. A task runs once, from
# /Run, as at a logon: nothing starts it again. /End ends its process as Task Scheduler does, with no word to it.
#
# What Linux cannot do: an exit code has eight bits, so /HRESULT's 0x80070002 arrives as 2.
$ErrorActionPreference = 'Stop'
$tasks = "$env:XDG_RUNTIME_DIR/tasks"

function Stop-Tasks([string]$Words, [int]$Code = 1) {
    [Console]::Error.WriteLine("ERROR: $Words")
    exit $Code
}

# The process of a task that runs, 0 for one that does not. One that has ended may still have an entry nobody has read.
function Get-TaskProcess([string]$File) {
    try {
        $id = [int][IO.File]::ReadAllText("$File.pid")
        if ([IO.File]::ReadAllText("/proc/$id/stat") -notmatch '\) [ZX] ') { return $id }
    } catch [IO.IOException] { }
    return 0
}

$verb = ''
$options = @{}
for ($i = 0; $i -lt $args.Count; $i++) {
    switch -Regex ($args[$i]) {
        '^/(Query|Create|Run|End|Delete)$' { $verb = $args[$i].Substring(1) }
        '^/(F|NH|HRESULT)$' { $options[$args[$i].Substring(1)] = $true }
        '^/(TN|TR|SC|RL|FO)$' { $option = $args[$i].Substring(1); $options[$option] = [string]$args[++$i] }
        default { Stop-Tasks "Invalid argument/option - '$($args[$i])'." }
    }
}
$name = ([string]$options.TN).Trim('\')
$file = Join-Path $tasks $name.Replace('\', '/')
if ($verb -ne 'Create' -and $name -and !(Test-Path -LiteralPath $file -PathType Leaf)) {
    Stop-Tasks 'The system cannot find the file specified.' $(if ($options.HRESULT) { 2 } else { 1 })
}
switch ($verb) {
    'Query' {
        if (!$name -and !($options.FO -eq 'CSV' -and $options.NH)) { Stop-Tasks "this computer's schtasks lists as CSV with no heading" }
        $files = if ($name) { Get-Item -LiteralPath $file } else { Get-ChildItem -LiteralPath $tasks -File -Recurse | Where-Object Extension -ne '.pid' | Sort-Object FullName }
        foreach ($task in $files) {
            $status = if (Get-TaskProcess $task.FullName) { 'Running' } else { 'Ready' }
            '"\{0}","N/A","{1}"' -f $task.FullName.Substring($tasks.Length + 1).Replace('/', '\'), $status
        }
    }
    'Create' {
        if ($options.SC -ne 'ONLOGON' -or $options.RL -ne 'LIMITED' -or !$name -or !$options.TR) { Stop-Tasks 'Access is denied.' }
        New-Item -ItemType Directory -Force -Path (Split-Path -Parent $file) | Out-Null
        [IO.File]::WriteAllText($file, $options.TR)
        "SUCCESS: The scheduled task `"$name`" has successfully been created."
    }
    'Run' {
        if ((Get-Content -Raw -LiteralPath $file) -notmatch '^"(?<program>[^"]+)" (?<rest>.+)$') { Stop-Tasks 'The system cannot find the file specified.' }
        if (!(Get-TaskProcess $file)) {
            Remove-Item -LiteralPath "$file.pid" -Force -ErrorAction SilentlyContinue
            # the account's variables, kept here in /etc/environment, whatever those of this program say
            foreach ($line in Get-Content -LiteralPath /etc/environment) {
                $variable, $value = $line -split '=', 2
                Set-Item -LiteralPath "env:$variable" -Value $value
            }
            # a session of its own, so it outlives this program and its terminal
            & /usr/bin/setsid --fork /bin/sh -c 'pid=$1 log=$2; shift 2; echo $$ > "$pid.new"; mv "$pid.new" "$pid"; exec "$@" < /dev/null >> "$log" 2>&1' task "$file.pid" "$env:XDG_RUNTIME_DIR/tasks.log" $Matches['program'] $Matches['rest'].Split(' ')
            while (!(Test-Path -LiteralPath "$file.pid")) { Start-Sleep -Milliseconds 20 }
        }
        "SUCCESS: Attempted to run the scheduled task `"$name`"."
    }
    'End' {
        $process = Get-TaskProcess $file
        if (!$process) { Stop-Tasks 'There is no running instance of the task.' }
        [Diagnostics.Process]::GetProcessById($process).Kill()
        while (Get-TaskProcess $file) { Start-Sleep -Milliseconds 20 }
        Remove-Item -LiteralPath "$file.pid"
        "SUCCESS: The scheduled task `"$name`" has been terminated successfully."
    }
    'Delete' {
        if (!$options.F) { Stop-Tasks "this computer's schtasks asks no question: /F" }
        # a task's process goes on without it, as on Windows
        Remove-Item -LiteralPath $file
        "SUCCESS: The scheduled task `"$name`" was successfully deleted."
    }
    default { Stop-Tasks 'Invalid syntax.' }
}
