Execute a PowerShell script via {{ .Exe }}; long-running scripts automatically move to background and return a shell ID.

<when_to_use>
Reach for this tool instead of bash when the work is Windows-native or quoting-sensitive:
- PowerShell cmdlets and .NET APIs: Get-Process, Get-ChildItem -Recurse, Get-CimInstance, registry hives, services, scheduled tasks, [System.IO.Compression], COM objects
- Windows path semantics (backslashes, drive roots, UNC shares) without MSYS path-translation surprises
- Passing exact strings to Windows programs whose argument parsing defeats bash's quoting layers
For portable shell work (grep/sed/git pipelines, unix-style tooling) stay with bash.
</when_to_use>

<transport>
The script travels base64-encoded (-EncodedCommand): write exactly the PowerShell you mean. Quotes, $variables, here-strings, and newlines all arrive verbatim - there is NO shell-quoting layer to escape through. Multi-line scripts are welcome.
</transport>

<semantics>
- Fresh {{ .Exe }} process per call (-NoProfile -NonInteractive): nothing persists between calls, and prompts for input fail fast instead of hanging
- stdout/stderr are captured as UTF-8
- Exit code is $LASTEXITCODE of the last native command (0 when none ran). A cmdlet failing with a NON-terminating error does not set the exit code - its error text still lands on stderr, so read it; set `$ErrorActionPreference = 'Stop'` when a failure should produce exit code 1
{{- if .Legacy }}
- This is Windows PowerShell 5.1: the `&&` and `||` chain operators are NOT supported (parse error). Chain statements with `;` and check $? or $LASTEXITCODE explicitly
{{- end }}
- Script length cap: ~{{ .MaxChars }} characters (Windows command-line limit). For longer scripts, write a .ps1 file with the write tool and invoke it from here with `&`
</semantics>

<execution>
1. command required; working_dir optional (defaults to current directory)
{{ if .BlockCommands }}2. Banned commands ({{ .BannedCommands }}) are rejected by a best-effort text match - explain to the user. {{ if not .AutoApprove }}Every call requires user permission; there is no read-only auto-approval for this tool{{ end }}{{ else }}2. Sysadmin mode is active. Every command is auto-approved, and the block list that catches dangerous commands at run time is switched off.{{ end }}
3. Foreground Auto-Background: scripts exceeding 1 minute (configurable via auto_background_after or its timeout alias) move to background and return a shell ID; they are not terminated. If both are set, auto_background_after wins
4. Set run_in_background=true for servers and other long-lived processes; manage with job_output / job_kill. Calling job_output without a shell_id lists jobs. Here timeout is a maximum runtime in seconds and terminates the job on expiry; auto_background_after has no effect. NEVER use Start-Process to detach a background process - use run_in_background instead
{{- if .JobReports }}
- A background script sends a <job-report> with its status and output when it finishes. Keep working, or end your turn if its result is the next thing you need; use job_output only to inspect it sooner
{{- else }}
- When you need a background script's result, job_output with wait=true waits for at most 2 minutes before returning its current output
{{- end }}
5. Very large outputs are truncated (head + tail kept)
</execution>

<examples>
Good: Get-ChildItem C:/dev/project -Filter *.sln -Recurse | Select-Object -ExpandProperty FullName
Good: $p = Get-Process -Name 'sis' -ErrorAction SilentlyContinue; if ($p) { "pid=$($p.Id) rss=$([math]::Round($p.WorkingSet64/1MB)) MB" } else { 'not running' }
Bad:  powershell -File script.ps1  (already inside PowerShell - just run `& script.ps1`, or paste the body directly)
</examples>
