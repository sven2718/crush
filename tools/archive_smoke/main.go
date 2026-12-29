// Command archive_smoke exercises the passive archiver against a
// real .crush/ data dir.  It will:
//
//  1. Open the project's crush.db.
//  2. Boot the archiver (cloning the archive tree from -remote
//     first if it doesn't exist yet).
//  3. Trigger one harmless mutation (rename a session to itself).
//  4. Wait long enough for the flush + push timers to fire.
//  5. Shut down (which forces a final flush + push).
//
// Useful for verifying the goroutine wakes up, clones/heals the tree,
// writes files, and pushes to the remote without bringing up the TUI
// or burning model API budget.  A `git init --bare` directory makes a
// perfectly good -remote for local testing.
//
// Build/run:
//
//	go run ./tools/archive_smoke -remote sven@pell:/home/sven/git/crushlogs.git
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/charmbracelet/crush/internal/archive"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
)

func main() {
	dataDir := flag.String("data-dir", ".crush", "path to crush data dir")
	remote := flag.String("remote", "", "archive remote URL (the archive_remote config value); empty disables archiving")
	wait := flag.Duration("wait", 35*time.Second, "wait between bootstrap and shutdown")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))

	ctx := context.Background()
	conn, err := db.Connect(ctx, *dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close()

	q := db.New(conn)
	sessions := session.NewService(q, conn, "")
	messages := message.NewService(q)

	cwd, _ := os.Getwd()
	var remotes []string
	if *remote != "" {
		remotes = []string{*remote}
	}
	a := archive.New(*dataDir, cwd, remotes, sessions, messages,
		func(m archive.StatusMsg) {
			level := "INFO"
			if m.Warn {
				level = "WARN"
			}
			fmt.Fprintf(os.Stderr, "toast[%s]: %s\n", level, m.Text)
		})
	if a == nil {
		fmt.Fprintln(os.Stderr, "archiver disabled - pass -remote <archive repo URL> to enable")
		os.Exit(2)
	}
	a.Start(ctx)
	fmt.Fprintln(os.Stderr, "archiver started; bootstrapping all sessions...")

	// Trigger one fresh event so the harness can observe a delta
	// even after a cold cache.
	list, err := sessions.List(ctx)
	if err == nil && len(list) > 0 {
		first := list[0]
		fmt.Fprintf(os.Stderr, "renaming session %s to itself to fire one event\n", first.ID[:8])
		if _, err := sessions.Rename(ctx, first.ID, first.Title); err != nil {
			fmt.Fprintln(os.Stderr, "rename:", err)
		}
	}

	fmt.Fprintf(os.Stderr, "waiting %s for flush + push timers to fire...\n", *wait)
	time.Sleep(*wait)

	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Stop(stopCtx); err != nil {
		fmt.Fprintln(os.Stderr, "stop:", err)
	}
	fmt.Fprintln(os.Stderr, "done")
}
