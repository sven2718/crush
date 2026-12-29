Execute shell commands. Commands that run past the timeout move to the background and return a shell ID.

<cross_platform>
Uses mvdan/sh interpreter (Bash-compatible on all platforms including Windows).
Use forward slashes for paths: "ls C:/foo/bar" not "ls C:\foo\bar".
{{- if .MsysUtils }}
System coreutils mode provides these Git for Windows (MSYS2) binaries: {{ .MsysUtils }}.
They take Windows paths only: use C:/foo/bar style; POSIX paths like /tmp or /c/foo will not resolve.
{{- else }}
Common shell builtins and Turtle core utilities are available on Windows.
{{- end }}
</cross_platform>

<usage_notes>
- Command required, working_dir optional (defaults to current directory)
- Commands run without an interactive terminal.
- grep, glob, view and ls are also available as dedicated tools for inspecting files.
- For source edits, edit, write and find_replace preserve existing line endings. On Windows, rewriting files with `sed` or `awk` can silently change them.
- Chain with ';' or '&&', avoid newlines except in quoted strings
- Each command runs in independent shell (no state persistence between calls)
</usage_notes>

<background_jobs>
- Run servers, watchers, and anything that never exits with run_in_background=true. Never append `&`.
- For foreground commands, `timeout` aliases `auto_background_after`: expiry moves the command to background without terminating it; an explicit `auto_background_after` wins
- With run_in_background=true, `timeout` instead bounds runtime in seconds and terminates the job on expiry; `auto_background_after` has no effect
- A background job buys you time; keep working instead of calling job_output right away.
{{- if .JobReports}}
- When a background job finishes you get a `<job-report>` with its exit status and output, starting a new turn if you are idle. When the rest of your work needs the job's result, end your turn instead of waiting on it.
- Use job_output for a progress check such as a server's startup log. No report comes for a job you stopped with job_kill, one whose finish job_output already showed you, or one that never exits.
{{- else}}
- Call job_output when the job's result is the next thing you need. wait=true blocks up to 2 minutes; use it only when waiting is the useful thing to do.
{{- end}}
- job_kill stops a job; call job_output with no shell_id to list this session's jobs and find a job ID you lost.
</background_jobs>
