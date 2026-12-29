// Package archive passively replicates a Crush data dir's session
// history into a sibling git working tree, so that pushing the working
// tree to a shared bare repo (typically on a home-LAN host) gives us
// off-machine, version-controlled, diff-friendly backups of every
// conversation, with zero new wire protocols invented in this codebase.
//
// # Design summary
//
// The archiver runs as a single background goroutine started from
// app.New.  It owns no state about the session store; it just listens
// on session/message pubsub events, marks session IDs dirty, and
// periodically syncs:
//
//  1. Every event coalesces on a single 30 s debounce (a previous
//     two-timer design wrote JSON every 2 s and pushed every 30 s,
//     which churned the working tree pointlessly because nothing
//     in-process reads the JSON files; only git does, and git only
//     reads them at commit time).  When the debounce fires we
//     re-render each dirty session, write it to disk, and immediately
//     run `git add / commit / pull --rebase / push`.
//  2. The archive working tree lives at <data-dir>/archive/ and is
//     wholly managed by crush: setting the `archive_remote` config
//     variable to the shared bare repo's URL (e.g.
//     `sven@pell:/home/sven/git/crushlogs.git`) opts the project in,
//     and the archiver then clones the tree on first run, repairs a
//     broken or non-git leftover by setting it aside and re-cloning,
//     and re-points a missing origin remote.  An empty
//     `archive_remote` disables archiving outright, even if a working
//     tree happens to exist on disk.  The value may also be a list
//     of candidate URLs for the same repo (a local path on the
//     archive host itself, an ssh URL on the LAN, another through an
//     external endpoint): candidates are probed in order at clone
//     time, and if the active remote later becomes unreachable the
//     archiver re-points origin at the first reachable candidate.
//  3. Files are laid out as
//     `<host>/<sanitized-cwd>/<session-uuid>.json`.  Per-host,
//     per-cwd subdirs mean two boxes pushing concurrently *almost*
//     never touch the same files.  "Almost" proved insufficient in
//     practice (see pullUpstream for the war stories), so the sync
//     path escalates through a recovery ladder instead of assuming
//     `git pull --rebase` always succeeds.  The add-scope pathspec
//     and the .gitattributes that pins line endings to LF remain as
//     the first line of defense: without them, a Windows host whose
//     system gitconfig sets autocrlf=true will happily re-stage CRLF
//     versions of other hosts' files and diverge the histories
//     irreparably.
//  4. Sven explicitly chose nested directories over a sanitized-flat
//     layout — git is comfortable with deep trees and the result is
//     much easier to browse.
//
// Shutdown is cooperative: app.Shutdown registers a cleanup func
// that calls Stop, which cancels our subscription, drains in-flight
// events from buffered subscriber channels, runs one final flush +
// push, and returns.  The app gives us a 5 s budget for that final
// pass; we allocate ~4 s for git to leave a margin.
package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/archive/archivepath"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/session/sessionjson"
)

// Single coalesce/debounce interval for both the JSON write and the
// git push.  30 s is long enough to absorb a whole agent turn (so
// streaming tokens don't trigger 150 wasted file rewrites) and short
// enough that an interactive task ends up in the remote repo within
// a turn or two.
const (
	syncDelay = 30 * time.Second

	// Final-flush budget on shutdown.  Slightly less than the 5 s
	// cleanup window app.Shutdown enforces, leaving margin for
	// scheduling overhead and the WaitGroup join.
	finalSyncBudget = 4 * time.Second

	// Consecutive gitSync failures before the user gets a toast
	// about a possible wedge.  Transient failures (network hiccup,
	// a peer pushing mid-sync) resolve in one or two cycles; three
	// in a row means something is stuck.
	syncWedgeThreshold = 3
)

// Archiver writes JSON snapshots of every session into a git working
// tree as the underlying SQLite DB changes, and pushes commits to a
// shared remote on a debounce.
type Archiver struct {
	root         string // absolute path of the working tree (the .crush/archive dir).
	relativePath string // <host>/<sanitized-cwd>; every file we write lands beneath this.
	gitBin       string // resolved path to `git`.

	sessions session.Service
	messages message.Service

	ctx    context.Context // canceled by Stop, tears down event subscriptions.
	cancel context.CancelFunc
	done   chan struct{} // closed when run() returns; Stop blocks until then.

	remotes   []string // candidate upstream URLs, in priority order; see config's archive_remote.
	remoteURL string   // the active upstream: the candidate the tree was cloned from / is pushed to.

	report func(StatusMsg) // nil-safe; see reportf.

	stopOnce sync.Once
}

// StatusMsg is published to the app's event stream on interesting
// archive transitions — cloning or healing the working tree, a sync
// that had to escalate into recovery, repeated sync failures.  The TUI
// renders them as status toasts.  Routine syncs never produce one:
// the archive is quiet bookkeeping until it needs attention.
type StatusMsg struct {
	Text string
	Warn bool
}

// reportf emits a StatusMsg, tolerating a nil reporter (tests, the
// smoke harness when nobody cares).
func (a *Archiver) reportf(warn bool, format string, args ...any) {
	if a.report == nil {
		return
	}
	a.report(StatusMsg{Text: fmt.Sprintf(format, args...), Warn: warn})
}

// New attempts to construct an archiver for the given Crush data dir.
// Returns nil (with no error) when archiving is disabled, which is the
// case exactly when remotes (the `archive_remote` config value) is
// empty or the `git` binary isn't on PATH.  The working tree itself is
// NOT checked here: when configured, run() clones or repairs
// <dataDir>/archive on first start (see ensureTree), so a fresh project
// clone needs no manual setup.  The active remote starts as the first
// candidate; ensureTree replaces it with the first *reachable* one.
func New(dataDir, workingDir string, remotes []string, sessions session.Service, messages message.Service, report func(StatusMsg)) *Archiver {
	if len(remotes) == 0 {
		// Archive disabled.  Log at debug so this doesn't add noise
		// for the common case of a project that doesn't archive.
		slog.Debug("Archive disabled: no archive_remote configured")
		return nil
	}
	root := archivepath.Root(dataDir)

	gitBin, err := exec.LookPath("git")
	if err != nil {
		slog.Warn("Archive disabled: git binary not found on PATH", "archive_dir", root)
		return nil
	}

	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	// archivepath.RelativeProjectPath uses forward slashes regardless
	// of OS: relativePath ends up in commit messages and inside
	// git-tracked paths where forward slashes are the universal
	// separator.
	rel := archivepath.RelativeProjectPath(host, workingDir)

	return &Archiver{
		root:         root,
		relativePath: rel,
		gitBin:       gitBin,
		remotes:      remotes,
		remoteURL:    remotes[0],
		sessions:     sessions,
		messages:     messages,
		report:       report,
		done:         make(chan struct{}),
	}
}

// ensureTree makes sure <data-dir>/archive is a healthy clone of the
// configured remote, cloning or repairing it if necessary.  Returns
// false (after logging the reason) when the tree couldn't be made
// usable; archiving is then disabled for the rest of this run and the
// next crush start retries from scratch.
//
// The failure modes handled here, in order:
//
//   - tree present and healthy: verify origin points at the
//     configured remote (adding it when missing) and go.
//   - .git present but the repo doesn't answer `rev-parse`: a
//     broken leftover (e.g. an interrupted clone) — set it aside and
//     re-clone.
//   - no .git, but the directory exists and is non-empty: hand-placed
//     debris — set it aside and clone.  Nothing is deleted; the
//     renamed copy stays on disk for manual inspection, and any
//     snapshots it held are derived state the bootstrap rescan
//     re-renders from the session DB anyway.
//   - directory missing or empty: plain clone.
//
// Clones go into a `<root>.clone-tmp` sibling renamed into place on
// success, so an interrupted clone can never masquerade as a healthy
// tree on the next run.
func (a *Archiver) ensureTree() bool {
	gitDir := filepath.Join(a.root, ".git")
	if st, err := os.Stat(gitDir); err == nil && st.IsDir() {
		if err := a.runGit(a.ctx, "rev-parse", "--git-dir"); err != nil {
			slog.Warn("Archive: .git present but repo is broken; re-cloning", "error", err)
			if !a.setAside("broken") || !a.clone() {
				return false
			}
		}
		a.ensureOrigin()
		return true
	}

	if entries, err := os.ReadDir(a.root); err == nil && len(entries) > 0 {
		if !a.setAside("pre-clone") {
			return false
		}
	}
	return a.clone()
}

// setAside renames the archive root to <root>.<why>-<utc-timestamp>,
// clearing the way for a fresh clone while keeping whatever was there
// on disk for manual inspection.
func (a *Archiver) setAside(why string) bool {
	aside := fmt.Sprintf("%s.%s-%s", a.root, why, time.Now().UTC().Format("20060102T150405Z"))
	if err := os.Rename(a.root, aside); err != nil {
		slog.Warn("Archive: failed to set aside existing directory; archiving disabled for this run",
			"from", a.root, "to", aside, "error", err)
		return false
	}
	slog.Warn("Archive: existing archive directory set aside", "moved_to", aside)
	a.reportf(true, "Session archive: healing working tree (old copy moved aside)")
	return true
}

// clone clones the configured remote into a temporary sibling and
// renames it into place on success.  With multiple candidates
// configured, each is probed in order with `git ls-remote` and the
// first one that answers is cloned; the winner becomes the active
// remoteURL.
func (a *Archiver) clone() bool {
	url := a.probeRemotes()
	if url == "" {
		slog.Warn("Archive: no candidate remote is reachable; archiving disabled for this run",
			"candidates", a.remotes)
		a.reportf(true, "Session archive: no reachable remote; archiving off for this run")
		return false
	}
	a.remoteURL = url
	tmp := a.root + ".clone-tmp"
	_ = os.RemoveAll(tmp) // sweep an interrupted earlier attempt
	a.reportf(false, "Session archive: cloning from %s...", a.remoteURL)
	if _, err := a.runGitDir(a.ctx, filepath.Dir(a.root), "clone", a.remoteURL, tmp); err != nil {
		slog.Warn("Archive: clone failed; archiving disabled for this run",
			"remote", a.remoteURL, "error", err)
		a.reportf(true, "Session archive: clone failed; archiving off for this run")
		_ = os.RemoveAll(tmp)
		return false
	}
	if err := os.Rename(tmp, a.root); err != nil {
		slog.Warn("Archive: failed to move fresh clone into place", "error", err)
		return false
	}
	slog.Info("Archive: cloned archive working tree", "remote", a.remoteURL, "path", a.root)
	a.reportf(false, "Session archive: clone complete")
	return true
}

// ensureOrigin verifies the tree's origin remote, adding it when the
// tree was created by something other than our clone path.  An origin
// that isn't one of the configured candidates is left alone (with a
// warning): re-pointing origin at a different archive and rebasing
// onto it is exactly the kind of automatic history surgery this
// package exists to avoid.  An origin that IS a candidate but not the
// first one is also left alone — reachability, not list order, is
// what matters, and repointRemote handles remotes that stop
// answering.
func (a *Archiver) ensureOrigin() {
	out, err := a.runGitCapture(a.ctx, "remote", "get-url", "origin")
	if err == nil {
		existing := strings.TrimSpace(out)
		if !slices.Contains(a.remotes, existing) {
			slog.Warn("Archive: origin is not among the configured archive_remote candidates; leaving tree as-is",
				"origin", existing, "configured", a.remotes)
			a.reportf(true, "Session archive: origin is %s, not in configured candidates; leaving as-is", existing)
			return
		}
		a.remoteURL = existing
		return
	}
	if err := a.runGit(a.ctx, "remote", "add", "origin", a.remoteURL); err != nil {
		slog.Warn("Archive: failed to add origin remote", "remote", a.remoteURL, "error", err)
	}
}

// probeRemotes returns the first configured candidate that answers
// `git ls-remote`, or "" when none do.  The probe is read-only,
// cheap, and fails fast on both missing local paths and unreachable
// ssh hosts, which makes it the right gate both at clone time and
// when considering a failover re-point.  Each candidate gets its own
// timeout so a hung ssh attempt can't starve the rest of the list.
func (a *Archiver) probeRemotes() string {
	for _, url := range a.remotes {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		_, err := a.runGitDir(ctx, filepath.Dir(a.root), "ls-remote", url, "HEAD")
		cancel()
		if err == nil {
			return url
		}
		slog.Debug("Archive: remote candidate not reachable", "remote", url, "error", err)
	}
	return ""
}

// repointRemote re-points origin at the first reachable candidate
// when the active remote has stopped answering — the "laptop came
// home from a trip" case, where the URL that worked yesterday no
// longer resolves but another candidate for the same repo does.
// Returns true when origin was re-pointed (the caller should retry
// the failed sync immediately).  A no-op when the active remote
// still answers (failure was something else) or when nothing
// reachable is on offer.
func (a *Archiver) repointRemote() bool {
	if len(a.remotes) < 2 {
		return false
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	_, err := a.runGitDir(ctx, filepath.Dir(a.root), "ls-remote", a.remoteURL, "HEAD")
	cancel()
	if err == nil {
		return false // active remote is fine; the sync failure lies elsewhere.
	}
	for _, url := range a.remotes {
		if url == a.remoteURL {
			continue
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		_, err := a.runGitDir(ctx, filepath.Dir(a.root), "ls-remote", url, "HEAD")
		cancel()
		if err != nil {
			continue
		}
		if err := a.runGit(a.ctx, "remote", "set-url", "origin", url); err != nil {
			slog.Warn("Archive: failed to re-point origin", "remote", url, "error", err)
			return false
		}
		slog.Warn("Archive: active remote unreachable; re-pointed origin",
			"from", a.remoteURL, "to", url)
		a.reportf(true, "Session archive: remote %s unreachable; switched to %s", a.remoteURL, url)
		a.remoteURL = url
		return true
	}
	return false
}

// ensureGitattributes writes a minimal .gitattributes pinning line
// endings to LF if the file does not already exist.  Failure here is
// non-fatal: the archive still works, it's just back to relying on
// the user's git config being benign.
func ensureGitattributes(root string) {
	p := filepath.Join(root, ".gitattributes")
	if _, err := os.Stat(p); err == nil {
		return // user already has one; respect it.
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("Archive: cannot stat .gitattributes; skipping init", "error", err)
		return
	}
	// `* eol=lf` forces LF in the working tree for every path and
	// implies the `text` attribute, so add-time normalization
	// catches any stray CRLF that snuck in on an earlier checkout.
	// Anything more elaborate (text=auto, per-extension rules)
	// would just be guessing — every file in this tree is a
	// crush-emitted JSON snapshot, all the same shape.
	if err := os.WriteFile(p, []byte("* eol=lf\n"), 0o644); err != nil {
		slog.Warn("Archive: failed to write .gitattributes", "error", err)
		return
	}
	slog.Info("Archive: wrote .gitattributes pinning eol=lf", "path", p)
}

// Start kicks off the background goroutine.  Must be called exactly
// once; the returned Archiver is otherwise inert.  ctx is the parent
// context (typically app.globalCtx); we derive a child we can cancel
// independently in Stop.
func (a *Archiver) Start(ctx context.Context) {
	if a == nil {
		return
	}
	a.ctx, a.cancel = context.WithCancel(ctx)
	go a.run()
}

// Stop blocks until the background goroutine has finished its final
// flush + push, or until the supplied context expires (caller's
// deadline wins; we don't extend it).  Safe to call multiple times.
func (a *Archiver) Stop(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.stopOnce.Do(func() {
		if a.cancel != nil {
			a.cancel()
		}
	})
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		// We don't try to nuke the goroutine here.  It owns the
		// working tree's git index; abandoning it mid-operation
		// would leave a lock file behind.  Better to let it finish
		// in the background and just report the timeout.
		return fmt.Errorf("archive shutdown timed out: %w", ctx.Err())
	}
}

// run is the single goroutine that owns the archiver's state.  All
// dirty/deleted bookkeeping and all timer arming happens here.
// Subscriptions are bounded by a.ctx; on cancellation the broker
// closes the channels and we fall through to the final-flush path.
func (a *Archiver) run() {
	defer close(a.done)

	// Bring up (or repair) the working tree before anything else.
	// On failure archiving is simply off for this run; the next
	// crush start retries.
	if !a.ensureTree() {
		return
	}

	// Drop a .gitattributes file if the working tree doesn't have
	// one yet.  This is the safety net that prevents Windows hosts
	// (whose system gitconfig usually sets core.autocrlf=true) from
	// silently committing CRLF versions of other hosts' LF files
	// when a fresh stat cache forces git to re-hash the working
	// tree under our `-c core.autocrlf=false` override.  The first
	// host to run after this code lands writes the file; every
	// host that pulls afterwards inherits it automatically.  We
	// leave any pre-existing attributes file alone — the user may
	// have customized it.
	ensureGitattributes(a.root)

	// Pre-create our host's subdirectory so the gitSync pathspec
	// always matches, even before the first snapshot lands.  The
	// shutdown path runs gitSync unconditionally to flush any
	// previously-unpushed commits, and `git add -A -- <path>`
	// errors out if <path> doesn't exist on disk.
	if err := os.MkdirAll(filepath.Join(a.root, a.relativePath), 0o755); err != nil {
		slog.Warn("Archive: failed to pre-create host subdirectory", "path", a.relativePath, "error", err)
	}

	sessionEvents := a.sessions.Subscribe(a.ctx)
	messageEvents := a.messages.Subscribe(a.ctx)

	dirty := make(map[string]struct{}) // session IDs whose JSON files need rewriting.
	deleted := make(map[string]string) // session ID -> last-known UUID for the file we still need to remove.
	var syncTimer <-chan time.Time     // nil = unarmed; single debounce covers flush + push.

	// Consecutive gitSync failures.  Individual failures are common
	// (network hiccups, a peer pushing mid-sync) and recover on their
	// own; a sustained streak is a wedge the user should hear about.
	// Toasted once when the streak reaches wedgeThreshold, and a
	// recovery toast when the streak breaks.
	syncFailures := 0

	armSync := func() {
		if syncTimer == nil {
			syncTimer = time.After(syncDelay)
		}
	}

	// One-shot bootstrap: catch any session whose on-disk
	// snapshot is missing or stale relative to its DB row.  This
	// covers two cases: a freshly cloned working tree that's
	// never been written to, and a re-run after the user mutated
	// a session via CLI (e.g. `crush session rename`) while
	// crush itself wasn't running.  Sessions whose JSON files
	// are already at least as fresh as session.UpdatedAt are
	// skipped — re-rendering up-to-date state on every startup
	// would race with shutdown on short-lived processes (smoke
	// harnesses, single-shot CLI commands) and produces no useful
	// work in the steady state.
	if existing, err := a.sessions.List(a.ctx); err == nil {
		for _, s := range existing {
			if !archivableSession(s.ID) {
				continue
			}
			if a.isSnapshotCurrent(s) {
				continue
			}
			dirty[s.ID] = struct{}{}
		}
		if len(dirty) > 0 {
			armSync()
		}
	} else {
		slog.Warn("Archive bootstrap: failed to list sessions", "error", err)
	}

	for {
		select {
		case ev, ok := <-sessionEvents:
			if !ok {
				sessionEvents = nil
			} else {
				a.recordSessionEvent(ev, dirty, deleted)
				armSync()
			}
		case ev, ok := <-messageEvents:
			if !ok {
				messageEvents = nil
			} else if ev.Payload.SessionID != "" {
				dirty[ev.Payload.SessionID] = struct{}{}
				armSync()
			}
		case <-syncTimer:
			syncTimer = nil
			if a.flush(dirty, deleted) {
				recovered, err := a.gitSync(a.ctx)
				if err != nil && a.repointRemote() {
					// Active remote died but another candidate
					// answered; retry once against the new URL
					// before counting this as a failure.
					recovered, err = a.gitSync(a.ctx)
				}
				if err != nil {
					slog.Warn("Archive git sync failed", "error", err)
					syncFailures++
					if syncFailures == syncWedgeThreshold {
						a.reportf(true, "Session archive: sync has failed %d times in a row; will keep retrying", syncFailures)
					}
					// Keep the changes locally; the next event
					// will re-arm the sync timer and retry.
				} else {
					if syncFailures >= syncWedgeThreshold {
						a.reportf(false, "Session archive: sync recovered after %d failures", syncFailures)
					}
					syncFailures = 0
				}
				if err == nil && recovered {
					// Recovery moved HEAD and upstream content
					// may now sit under our subtree; re-render
					// everything and push the repaired snapshots
					// right away.
					a.rescanSessions(dirty)
					if a.flush(dirty, deleted) {
						if _, err := a.gitSync(a.ctx); err != nil {
							slog.Warn("Archive post-recovery sync failed", "error", err)
						}
					}
				}
			}
		case <-a.ctx.Done():
			a.shutdown(sessionEvents, messageEvents, dirty, deleted)
			return
		}

		// If both subscriptions have been closed (broker shutdown,
		// not us), we're done draining; finalize and exit.
		if sessionEvents == nil && messageEvents == nil {
			a.shutdown(nil, nil, dirty, deleted)
			return
		}
	}
}

// recordSessionEvent updates dirty / deleted maps based on a session
// pubsub event.  Deletes are tracked separately because once the row
// is gone from the DB we can't render it anymore — we just need to
// remember the file to remove on disk.
func (a *Archiver) recordSessionEvent(ev pubsub.Event[session.Session], dirty map[string]struct{}, deleted map[string]string) {
	id := ev.Payload.ID
	if id == "" {
		return
	}
	// Title-generation sub-sessions are bookkeeping noise; skip them.
	// Task sub-sessions (agent tool, agentic_fetch) carry the
	// sub-agent's full transcript including reasoning, which is
	// exactly what post-hoc session analysis wants, so they archive
	// like any other session.
	if !archivableSession(id) {
		return
	}
	switch ev.Type {
	case pubsub.DeletedEvent:
		delete(dirty, id)
		deleted[id] = ev.Payload.ID
	default:
		delete(deleted, id)
		dirty[id] = struct{}{}
	}
}

// flush walks the dirty/deleted maps, writes or removes JSON files on
// disk, and clears the maps.  Returns true if anything was actually
// changed (so the caller knows whether to arm the push timer).
//
// Per-session errors are logged and skipped: a corrupt session
// shouldn't block the rest of the archive.  We make no effort to
// roll back partial writes — the next cycle will re-render anyway.
func (a *Archiver) flush(dirty map[string]struct{}, deleted map[string]string) bool {
	changed := false

	for id := range dirty {
		if err := a.writeSession(id); err != nil {
			slog.Warn("Archive write failed", "session_id", id, "error", err)
			continue
		}
		delete(dirty, id)
		changed = true
	}

	for id := range deleted {
		path := a.pathForSession(id)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("Archive delete failed", "session_id", id, "error", err)
			continue
		}
		delete(deleted, id)
		changed = true
	}

	return changed
}

// writeSession renders a single session and writes its JSON file
// atomically (write-then-rename) so a concurrent reader (or git
// itself, mid-add) never sees a half-written file.  Two-space indent
// puts each part on its own line for clean per-line diffs.
func (a *Archiver) writeSession(id string) error {
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()

	sess, err := a.sessions.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("loading session: %w", err)
	}
	if !archivableSession(sess.ID) {
		// Late filter: a session can become a title sub-session in
		// theory only via direct DB writes, but the cheap check is
		// cheaper than a surprise.
		return nil
	}

	msgs, err := a.messages.List(ctx, id)
	if err != nil {
		return fmt.Errorf("listing messages: %w", err)
	}

	msgPtrs := make([]*message.Message, len(msgs))
	for i := range msgs {
		msgPtrs[i] = &msgs[i]
	}
	snap := sessionjson.Render(sess, msgPtrs)

	buf := &bytes.Buffer{}
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		return fmt.Errorf("encoding json: %w", err)
	}

	path := a.pathForSession(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// archivableSession reports whether a session belongs in the JSON
// archive.  Everything does, except title-generation sub-sessions
// (their IDs are "title-<parent id>"), which are pure bookkeeping.
func archivableSession(id string) bool {
	return !strings.HasPrefix(id, "title-")
}

// pathForSession returns the absolute path to a session's JSON file
// inside the working tree.
func (a *Archiver) pathForSession(id string) string {
	return filepath.Join(a.root, a.relativePath, id+".json")
}

// isSnapshotCurrent reports whether the on-disk JSON for a session
// is at least as fresh as the session's DB UpdatedAt timestamp.
// Used by the bootstrap path to skip already-archived sessions, so
// a steady-state re-run is a no-op rather than churning every file
// on disk.  Returns false if the file is missing, unreadable, or
// older than UpdatedAt — all of which mark the session as needing a
// rewrite.  We compare in seconds because that's the resolution of
// session.UpdatedAt (sqlite strftime('%s','now')); finer comparisons
// would race against the timestamp granularity.
func (a *Archiver) isSnapshotCurrent(sess session.Session) bool {
	fi, err := os.Stat(a.pathForSession(sess.ID))
	if err != nil {
		return false
	}
	return fi.ModTime().Unix() >= sess.UpdatedAt
}

// gitSync runs the standard "save my changes upstream" dance: commit
// whatever flush staged, pull to absorb other hosts' pushes, then push.
//
// `git add` is scoped to our own relative path plus the root-level
// .gitattributes (which any host may legitimately touch on first
// run).  The scoping is defense in depth against the autocrlf
// footgun: even if .gitattributes ever gets removed or the working
// tree picks up CRLF noise from a stale checkout, we will never
// stage another host's files and so can't poison shared paths.
// We re-call ensureGitattributes here so the .gitattributes
// pathspec always matches — git add errors out if any pathspec
// matches no path on disk.
//
// Returns recovered=true when pullUpstream had to escalate past a
// plain rebase: upstream content may then have landed under our own
// subtree with fresh mtimes but stale data, and the caller should
// schedule a full re-render from the session DB (see rescanSessions).
func (a *Archiver) gitSync(ctx context.Context) (bool, error) {
	ensureGitattributes(a.root)
	if err := a.runGit(ctx, "add", "-A", "--",
		".gitattributes",
		a.relativePath,
	); err != nil {
		return false, fmt.Errorf("git add: %w", err)
	}

	// Skip commit if nothing's staged.  `git diff --cached --quiet`
	// exits 0 when the index is clean, 1 when there are staged
	// changes.  Anything else is a real error.
	hasStagedChanges, err := a.gitHasStagedChanges(ctx)
	if err != nil {
		return false, fmt.Errorf("git diff --cached: %w", err)
	}

	if hasStagedChanges {
		// a.relativePath already encodes the host + cwd, so we
		// don't prepend the host again here.  Format:
		// "gehenna/c/dev/leviathan: snapshot 2026-...".
		msg := fmt.Sprintf("%s: snapshot %s",
			a.relativePath,
			time.Now().UTC().Format(time.RFC3339),
		)
		if err := a.runGit(ctx, "commit", "-m", msg); err != nil {
			return false, fmt.Errorf("git commit: %w", err)
		}
	}

	// Refresh the index stat cache across the whole working tree
	// before pull --rebase.  Our scoped `git add` only touched our
	// own subtree's stat entries; any other host's paths whose
	// stat metadata is stale (typical after a manual recovery: a
	// hard reset, a `git checkout-index --force`, or anything else
	// that rewrites file mtimes without touching the index) would
	// otherwise make pull --rebase refuse with "You have unstaged
	// changes" even though every byte matches the index.  When
	// real unstaged changes exist update-index exits non-zero; we
	// ignore that and let the pull ladder produce its normal error,
	// which the caller already knows how to handle.
	_ = a.runGit(ctx, "update-index", "--refresh")

	recovered, err := a.pullUpstream(ctx)
	if err != nil {
		return false, fmt.Errorf("git pull: %w", err)
	}

	// `git push` on Windows over OpenSSH frequently exits non-zero
	// on otherwise-successful pushes: the SSH transport reports a
	// non-graceful close after the remote has already accepted the
	// pack.  We detect those cases by looking for the canonical
	// success markers in the combined output ("Everything up-to-date"
	// or a `<src> -> <dst>` ref-update line) and treating any other
	// non-zero exit as a real failure.
	//
	// On real failure we run one pull-then-push retry.  This is
	// useful when the failure was a fast-forward rejection (a peer
	// host pushed between our pull and our push) and harmless when
	// it wasn't — the next debounce will retry from scratch anyway.
	out, err := a.push(ctx)
	if err == nil || pushLooksSuccessful(out) {
		return recovered, nil
	}
	slog.Info("Archive push failed, retrying after rebase", "first_error", err)
	recovered2, err2 := a.pullUpstream(ctx)
	recovered = recovered || recovered2
	if err2 != nil {
		return recovered, fmt.Errorf("git pull (push retry): %w", err2)
	}
	out2, err2 := a.push(ctx)
	if err2 == nil || pushLooksSuccessful(out2) {
		return recovered, nil
	}
	return recovered, fmt.Errorf("git push (retry): %w (output: %s)", err2, strings.TrimSpace(out2))
}

// hasUpstream reports whether the current branch has an upstream
// configured.  False after cloning a freshly initialized (empty)
// shared remote, until our first push establishes one.
func (a *Archiver) hasUpstream(ctx context.Context) bool {
	_, err := a.runGitCapture(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	return err == nil
}

// push pushes the current branch, establishing the upstream on the
// first push against an empty remote.
func (a *Archiver) push(ctx context.Context) (string, error) {
	if !a.hasUpstream(ctx) {
		return a.runGitCapture(ctx, "push", "-u", "origin", "HEAD")
	}
	return a.runGitCapture(ctx, "push")
}

// pullUpstream integrates whatever other hosts have pushed since our
// last sync, escalating through increasingly forceful strategies when
// the plain path fails.  Returns recovered=true when a non-plain
// strategy moved HEAD: upstream content may then have landed under
// our own subtree, and the caller should schedule a full re-render
// from the session DB.
//
// The ladder exists because the "disjoint subtrees" invariant this
// package was built on has failed in the wild more than once:
//
//   - fintech, May-Jul 2026: an ancient local commit conflicted with
//     upstream on another project's session file; the old
//     abort-and-retry-next-cycle loop replayed the same doomed rebase
//     850+ times over ten weeks and never pushed again until the repo
//     was repaired by hand.
//   - svenchat, Jun-Jul 2026: a hand-edited README left unstaged
//     blocked pull --rebase outright ("You have unstaged changes"),
//     wedging the sync loop for three weeks.
//
// Both wedges are fully recoverable — the JSON files are derived
// state, re-renderable from the session DB — so the ladder trades a
// little git cleanliness for never needing a human to unstick the
// loop.
func (a *Archiver) pullUpstream(ctx context.Context) (bool, error) {
	// Level 0: no upstream configured at all.  That's the first
	// sync against a freshly initialized (empty) shared remote:
	// there is nothing to integrate yet, so skip straight to the
	// push, which will establish the upstream via -u.
	if !a.hasUpstream(ctx) {
		return false, nil
	}

	// Level 1: plain rebase.  Expected to succeed essentially
	// always: hosts only stage their own subtree, so replays are
	// content-free.  --autostash rides foreign working-tree edits
	// (a hand-tweaked README, debris from a crashed run) along
	// instead of letting them wedge every future sync.
	if err := a.runGit(ctx, "pull", "--rebase", "--autostash"); err == nil {
		return false, nil
	}
	_ = a.runGit(ctx, "rebase", "--abort") // ignore: only succeeds if a rebase was actually in progress.

	// Level 2: rebase with -X ours.  During a rebase the ours/theirs
	// roles swap: "ours" is the upstream base we're replaying onto,
	// "theirs" is our own local commit.  We want upstream to win
	// conflicting hunks — for snapshot files that means the freshest
	// committed render, and anything the remote clobbers under our
	// subtree gets re-rendered from the DB by the rescan pass.
	if err := a.runGit(ctx, "pull", "--rebase", "--autostash", "-X", "ours"); err == nil {
		slog.Warn("Archive sync recovered via rebase -X ours; scheduling full re-render")
		a.reportf(true, "Session archive: sync conflict auto-resolved (upstream won); re-rendering local snapshots")
		return true, nil
	}
	_ = a.runGit(ctx, "rebase", "--abort")

	// Level 3: merge with -X theirs.  Catches conflict shapes a
	// rebase can't replay at all.  A merge commit in a bookkeeping
	// repo is fine; nobody reads this history for narrative.
	if err := a.runGit(ctx, "pull", "--no-rebase", "--autostash", "-X", "theirs"); err == nil {
		slog.Warn("Archive sync recovered via merge -X theirs; scheduling full re-render")
		a.reportf(true, "Session archive: sync conflict auto-resolved (merge); re-rendering local snapshots")
		return true, nil
	}
	_ = a.runGit(ctx, "merge", "--abort")

	// Level 4 (last resort): preserve the diverged local history
	// under a recovery branch and hard-reset to the remote.  Nothing
	// is lost: the branch keeps every local commit addressable, and
	// our snapshots re-render from the session DB.  Guarded by an
	// explicit fetch so a plain network outage can't trick us into
	// dropping local commits onto a stale origin/main.
	if err := a.runGit(ctx, "fetch", "origin"); err != nil {
		return false, fmt.Errorf("all pull strategies failed; fetch also broken (network?): %w", err)
	}
	backup := "archive-recovery-" + time.Now().UTC().Format("20060102T150405Z")
	if err := a.runGit(ctx, "branch", "-f", backup, "HEAD"); err == nil {
		if err := a.runGit(ctx, "reset", "--hard", "origin/main"); err == nil {
			slog.Warn("Archive sync recovered by reset to origin/main", "backup_branch", backup)
			a.reportf(true, "Session archive: reset to origin (local history kept on %s)", backup)
			return true, nil
		}
	}

	return false, errors.New("all pull recovery strategies exhausted")
}

// rescanSessions marks every top-level session dirty, bypassing the
// freshness check.  A recovery sync may have replaced files under our
// subtree with upstream (older) content while leaving fresh checkout
// mtimes, which the mtime-based bootstrap check cannot detect.
// Re-rendering everything from the DB is the only way to be sure
// disk matches the session store again; a few hundred JSON renders
// is cheap insurance at recovery frequency.
func (a *Archiver) rescanSessions(dirty map[string]struct{}) {
	existing, err := a.sessions.List(a.ctx)
	if err != nil {
		slog.Warn("Archive rescan: failed to list sessions", "error", err)
		return
	}
	for _, s := range existing {
		if s.ParentSessionID != "" {
			continue
		}
		dirty[s.ID] = struct{}{}
	}
}

// pushLooksSuccessful reports whether `git push`'s combined output
// contains the canonical "remote accepted our work" markers,
// regardless of whether the underlying transport then exited 0.
// We key on positive markers (a ref-update line ending in
// `<src> -> <dst>`, or the literal `Everything up-to-date`) so that
// failures that happen to omit the word "rejected" — auth errors,
// host-key changes, connection timeouts — are *not* silently
// swallowed.
func pushLooksSuccessful(out string) bool {
	if strings.Contains(out, "Everything up-to-date") {
		return true
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// `! [rejected]`, `error:`, `fatal:` lines never count
		// as success even when they later contain ` -> `.
		if strings.HasPrefix(line, "!") ||
			strings.HasPrefix(line, "error:") ||
			strings.HasPrefix(line, "fatal:") {
			continue
		}
		// A successful ref update from `git push` looks like
		//   `   <oldsha>..<newsha>  <src> -> <dst>`
		// or `* [new branch]      <src> -> <dst>`.  The ` -> `
		// arrow on a non-error line is enough — we don't need
		// to parse the sha/ref shape precisely.
		if strings.Contains(line, " -> ") {
			return true
		}
	}
	return false
}

// gitHasStagedChanges returns true if there are staged changes in
// the working tree (i.e. `git diff --cached --quiet` would exit
// non-zero with exit code 1).  Anything else — exit 0 (clean) or
// some other non-zero (real error) — is returned as-is.
func (a *Archiver) gitHasStagedChanges(ctx context.Context) (bool, error) {
	_, err := a.runGitCapture(ctx, "diff", "--cached", "--quiet")
	if err == nil {
		return false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

// runGit executes a git command in the working tree, returning an
// error wrapped with the trimmed combined output for context.  We
// pin a few config values for every invocation rather than relying
// on whatever the user (or git's autocrlf default) happens to have
// set globally:
//
//   - core.autocrlf=false: the archive holds JSON files we always
//     write with LF endings.  If autocrlf is on, git considers the
//     working tree perpetually modified (LF on disk, would-be CRLF
//     in the index), which makes pull --rebase refuse to run with
//     "You have unstaged changes" even after a clean commit.
//   - commit.gpgsign=false / tag.gpgsign=false: the archive's
//     commits are bookkeeping noise; if the user has signing
//     globally enabled but no key for this context, signing
//     prompts would block the push pipeline forever.
func (a *Archiver) runGit(ctx context.Context, args ...string) error {
	out, err := a.runGitCapture(ctx, args...)
	if err == nil {
		return nil
	}
	// Trim the output: long stderr blobs from `git push` (auth
	// prompts, key fingerprints) hurt log readability.
	trimmed := strings.TrimSpace(out)
	if len(trimmed) > 1024 {
		trimmed = trimmed[:1024] + "...(truncated)"
	}
	return fmt.Errorf("%s: %w (output: %s)", strings.Join(args, " "), err, trimmed)
}

// runGitCapture is the low-level form of runGit: it returns the
// command's combined stdout+stderr alongside any exec error, with
// no further wrapping.  Used by the push path where we need to
// distinguish the Windows-OpenSSH "exit non-zero after successful
// transfer" quirk from a real failure, and by gitHasStagedChanges
// where we care about the exit-code shape rather than the output.
func (a *Archiver) runGitCapture(ctx context.Context, args ...string) (string, error) {
	return a.runGitDir(ctx, a.root, args...)
}

// runGitDir is runGitCapture with an explicit working directory, for
// the few operations (clone) that run before the archive tree itself
// exists.
func (a *Archiver) runGitDir(ctx context.Context, dir string, args ...string) (string, error) {
	full := []string{
		"-C", dir,
		"-c", "core.autocrlf=false",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, a.gitBin, full...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// shutdown is the final-flush path.  Drains any events the broker
// already buffered before our subscription ctx fired, flushes
// remaining dirty sessions to disk, and runs one bounded git sync.
// Errors are logged but don't propagate — Stop only cares that we
// returned within its deadline.
func (a *Archiver) shutdown(sessionEvents <-chan pubsub.Event[session.Session], messageEvents <-chan pubsub.Event[message.Message], dirty map[string]struct{}, deleted map[string]string) {
	// Drain any events the broker had already buffered.  Bounded
	// loop: 64-event subscriber buffer + the broker's 1000-event
	// store gives a hard ceiling on iterations regardless of how
	// fast events arrive.
	drainDeadline := time.After(200 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev, ok := <-sessionEvents:
			if !ok {
				sessionEvents = nil
			} else {
				a.recordSessionEvent(ev, dirty, deleted)
			}
		case ev, ok := <-messageEvents:
			if !ok {
				messageEvents = nil
			} else if ev.Payload.SessionID != "" {
				dirty[ev.Payload.SessionID] = struct{}{}
			}
		case <-drainDeadline:
			break drainLoop
		default:
			if sessionEvents == nil && messageEvents == nil {
				break drainLoop
			}
			// No event ready right now and at least one channel
			// still open: stop polling instead of busy-looping.
			break drainLoop
		}
	}

	// Final flush + push runs on a fresh ctx with an explicit
	// budget; a.ctx is already canceled, so we can't reuse it.
	finalCtx, cancel := context.WithTimeout(context.Background(), finalSyncBudget)
	defer cancel()

	// flush() uses a.ctx for its DB reads via writeSession; on a
	// canceled ctx those will fail.  Swap in finalCtx temporarily.
	prev := a.ctx
	a.ctx = finalCtx
	defer func() { a.ctx = prev }()

	a.flush(dirty, deleted)

	// Always run gitSync on shutdown, even if flush had nothing to
	// do.  Pre-shutdown commits could have been left unpushed by an
	// earlier failed sync; gitSync is a cheap no-op on a clean
	// working tree, so this is safe to run unconditionally.  If the
	// sync had to escalate into recovery, re-render everything once
	// more and push the repaired snapshots within the same budget —
	// whatever doesn't make it lands on disk and goes out with the
	// next run's first sync.
	recovered, err := a.gitSync(finalCtx)
	if err != nil {
		slog.Warn("Archive final sync failed", "error", err)
		return
	}
	if recovered {
		a.rescanSessions(dirty)
		a.flush(dirty, deleted)
		if _, err := a.gitSync(finalCtx); err != nil {
			slog.Warn("Archive post-recovery sync failed", "error", err)
		}
	}
}
