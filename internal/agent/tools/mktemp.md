Create an empty file or directory in the OS temp area and return its absolute path; use this whenever you need scratch working space.

<usage>
Reach for `mktemp` whenever the next step is "write some bytes somewhere I can delete later":
- intermediate files for multi-step bash pipelines (`git diff > "$P"`, then `wc -l "$P"`),
- patch / diff scratch buffers,
- holding command output you'll process in the next step,
- sandboxing a one-off reproduction.

NEVER write scratch files inside the working directory (e.g. `./tmp/foo`,
`.scratch.txt`, `./.note`). A wide `git add -A` will sweep them into the
user's repo, and even a careful add can grab them if the names look
plausibly intentional. Use `mktemp` instead.

NEVER reach for `/tmp/foo` directly either: under Crush's Go shell
emulation on Windows `/tmp` does not exist, and the redirect silently
creates `./tmp/foo` inside whatever the bash tool's cwd is — exactly
the bug above.
`mktemp` returns an OS-appropriate absolute path every time.
On Windows the path comes back with forward slashes, ready to paste
into a bash command.
</usage>

<parameters>
- `kind` (optional, default "file"): "file" creates an empty regular
  file; "dir" creates an empty directory.
- `prefix` (optional, default "scratch-"): added before the unique
  random component of the name.
- `suffix` (optional, default ""): added after the unique random
  component — typically a file extension like `.txt`, `.go`, `.patch`.
</parameters>

<return>
A single line: the absolute path of the freshly-created file or
directory. The path is inside an OS-specific temp area (e.g.
`%LOCALAPPDATA%/Temp/crush/session-<pid>-<rand>/...` on Windows,
`/tmp/crush/session-<pid>-<rand>/...` on Linux/macOS).

`write` and `edit` against the returned path Just
Work in the same turn: `mktemp` stamps a read record for the new
file so the staleness check sees it as fresh.  You do NOT need to
call `view` against it before writing.
</return>

<lifetime>
Paths returned by `mktemp` live in a per-process scratch directory
that Crush removes when it exits cleanly. Stale scratch directories
from older sessions are also swept on startup once they're more than
24 hours old.

Do not rely on these paths surviving a Crush restart, and do not use
them for anything the user might want to keep — they are exactly
"yesterday's intermediate" by design.
</lifetime>
