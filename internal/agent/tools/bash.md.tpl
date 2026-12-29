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

<execution_steps>
1. Directory Verification: If creating directories/files, use LS tool to verify parent exists
2. Security Check: Dangerous commands ({{ .BannedCommands }}) require explicit user approval with a warning popup in normal mode; YOLO mode blocks them without asking; Sysadmin mode approves them without asking. Safe read-only commands always execute without prompts
3. Command Execution: Execute with proper quoting, capture output
4. Auto-Background: Commands exceeding 1 minute (default, configurable via `auto_background_after`) automatically move to background and return shell ID
5. Output Processing: Truncate if exceeds {{ .MaxOutputLength }} characters. The truncation marker names a file holding the complete output - read it with the view tool when the omitted middle matters
6. Return Result: Include errors, metadata with <cwd></cwd> tags
</execution_steps>

<usage_notes>
- Command required, working_dir optional (defaults to current directory)
- IMPORTANT: Use Grep/Glob/Agent tools instead of 'find'/'grep'. Use View/LS tools instead of 'cat'/'head'/'tail'/'ls'
- Chain with ';' or '&&', avoid newlines except in quoted strings
- Each command runs in independent shell (no state persistence between calls)
- Prefer absolute paths over 'cd' (use 'cd' only if user explicitly requests)
- Run privileged commands with plain `sudo`, never `sudo -n`: the user can approve with Touch ID or another PAM method, and without one sudo fails at once ("a terminal is required") instead of hanging. Each command authenticates separately
{{- if .RgAvailable }}
- Ripgrep (`rg`) is available; prefer it over `grep` for faster, more intuitive searching
{{- end }}
{{- if .Terminal }}
- Commands that need a terminal (password prompts, confirmations, full-screen TUIs) belong in the terminal tool.
{{- else }}
- Commands that need a terminal (password prompts, confirmations, full-screen TUIs) cannot run here; ask the user to run them.
{{- end }}
</usage_notes>

<background_jobs>
- Run servers, watchers, and anything that never exits with run_in_background=true. Never append `&`.
- Builds, tests, git, and short scripts run in the foreground.
- A background job buys you time; keep working instead of calling job_output right away.
{{- if .JobReports}}
- When a background job finishes you get a `<job-report>` with its exit status and output, starting a new turn if you are idle. When the rest of your work needs the job's result, end your turn instead of waiting on it.
- Use job_output for a progress check such as a server's startup log. No report comes for a job you stopped with job_kill, one whose finish job_output already showed you, or one that never exits.
{{- else}}
- Call job_output when the job's result is the next thing you need. wait=true blocks up to 2 minutes; use it only when waiting is the useful thing to do.
{{- end}}
- job_kill stops a job; call job_output with no shell_id to list this session's jobs and find a job ID you lost.
</background_execution>

<git_commits>
When the user or project instructions call for a commit, follow the project's conventions. Otherwise leave changes uncommitted. For a commit:
1. Run `git status`, `git diff`, and `git log -n 5` together to see the changes and the repo's message style.
2. Stage only relevant files. Leave git config alone. A commit does not imply permission to push.
3. Write the message for a future reader who doesn't know the code: say why the change exists and what it enables, not which files or functions changed. First line under 72 characters, clear verb ("add" a capability, "update" an enhancement, "fix" a bug). Add a body only when the reasoning needs it.
4. Unless the project specifies its own format, commit{{ if or (eq .Attribution.TrailerStyle "assisted-by") (eq .Attribution.TrailerStyle "co-authored-by")}} with attribution{{ end }} using a HEREDOC:
   git commit -m "$(cat <<'EOF'
Commit message here.
{{ if .Attribution.GeneratedWith }}

💘 Generated with Crush
{{- end}}
{{- if eq .Attribution.TrailerStyle "assisted-by" }}

Assisted-by: Crush:{{ .ModelID }}
{{- else if eq .Attribution.TrailerStyle "co-authored-by" }}

Co-Authored-By: Crush <crush@charm.land>
{{- end }}
EOF
)"
5. If a pre-commit hook fails, fix and retry once. If the hook changed files, amend.
</git_commits>

<pull_requests>
Only open or update a PR when the user asks.{{ if .GhAvailable }} Use `gh` for all GitHub tasks.{{ end }}
1. Check `git status`, whether the branch tracks its remote, and `git log` plus `git diff main...HEAD` for every commit since main.
2. Branch, commit, and push with `-u` as needed.
3. Write a title and a 1-2 bullet body about why, covering all the changes, readable without the diff. Create it with a HEREDOC:
   gh pr create --title "title" --body "$(cat <<'EOF'
<summary>
{{- if .Attribution.GeneratedWith }}

💘 Generated with Crush
{{- end }}
EOF
)"
</pull_requests>
