// Command title_smoke exercises the post-fork title-regeneration
// path against a real .crush/ data dir.  Boots the full crush app
// (which initializes the agent coordinator with real model
// credentials), looks up the supplied session by hash prefix, calls
// AgentCoordinator.ResampleTitle, prints the before/after titles,
// and shuts down.
//
// Useful for verifying the small-model title pass works end-to-end
// without driving the TUI or actually forking a session.  Build:
//
//	go build -o ./bin/title_smoke.exe ./tools/title_smoke.go
//
// Run from inside a project that has a working .crush/crush.db:
//
//	./bin/title_smoke.exe <session-hash-prefix>
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/app"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/session"
)

func main() {
	dataDir := flag.String("data-dir", ".crush", "path to crush data dir")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: title_smoke <session-hash-prefix>")
		os.Exit(2)
	}
	prefix := flag.Arg(0)

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Pass an explicit working directory so the in-app archiver
	// (started by app.New if .crush/archive exists) writes under
	// the project's regular host/cwd subdir rather than
	// "unknown-cwd/".  config.Init falls back to "" when the
	// first arg is empty, which would otherwise pollute the
	// shared archive remote with smoke-harness artifacts.
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "getwd:", err)
		os.Exit(1)
	}
	store, err := config.Init(ctx, cwd, *dataDir, false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}

	conn, err := db.Connect(ctx, store.Config().Options.DataDirectory)
	if err != nil {
		fmt.Fprintln(os.Stderr, "db:", err)
		os.Exit(1)
	}
	defer conn.Close()

	a := app.New(ctx, conn, store, nil)
	defer a.Shutdown()
	if err := a.InitCoderAgentNonInteractive(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err)
		os.Exit(1)
	}

	if a.AgentCoordinator == nil {
		fmt.Fprintln(os.Stderr, "agent coordinator nil; check provider config")
		os.Exit(1)
	}

	// Resolve session by hash prefix.
	list, err := a.Sessions.List(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "list:", err)
		os.Exit(1)
	}
	var src session.Session
	for _, s := range list {
		if strings.HasPrefix(session.HashID(s.ID), prefix) {
			src = s
			break
		}
	}
	if src.ID == "" {
		fmt.Fprintf(os.Stderr, "no session matching prefix %q\n", prefix)
		os.Exit(1)
	}

	fmt.Printf("session: %s\n", session.HashID(src.ID)[:12])
	fmt.Printf("before:  %q\n", src.Title)

	if err := a.AgentCoordinator.ResampleTitle(ctx, src.ID); err != nil {
		fmt.Fprintln(os.Stderr, "generate-title:", err)
		os.Exit(1)
	}

	after, err := a.Sessions.Get(ctx, src.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reload:", err)
		os.Exit(1)
	}
	fmt.Printf("after:   %q\n", after.Title)
}
