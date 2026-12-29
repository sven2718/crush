package tools

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/log"
)

var getRg = sync.OnceValue(func() string {
	if testing.Testing() {
		return ""
	}
	path, err := exec.LookPath("rg")
	if err != nil {
		if log.Initialized() {
			slog.Warn("Ripgrep (rg) not found in $PATH. Some grep features might be limited or slower.")
		}
		return ""
	}
	return path
})

func getRgCmd(ctx context.Context, globPattern string) *exec.Cmd {
	name := getRg()
	if name == "" {
		return nil
	}
	// Note: we intentionally do not pass -L (follow symlinks). Following
	// symlinks lets rg escape the search root (into module caches, the nix
	// store, $HOME, etc.) and chase cycles, which pins all cores and can
	// hang. This keeps glob scoped to the tree it was pointed at, matching
	// the grep search command.
	args := []string{"--files", "--null"}
	if globPattern != "" {
		if !filepath.IsAbs(globPattern) && !strings.HasPrefix(globPattern, "/") {
			globPattern = "/" + globPattern
		}
		args = append(args, "--glob", globPattern)
	}
	return exec.CommandContext(ctx, name, args...)
}

func rgHeavyweightExcludes() []string {
	excludes := make([]string, 0, len(fsext.HeavyweightDirNames())*2)
	for _, name := range fsext.HeavyweightDirNames() {
		// A slashless basename prunes matching directories at walk time.
		excludes = append(excludes, "--glob", "!"+name)
	}
	return excludes
}

func getRgSearchCmd(ctx context.Context, opts searchOptions) *exec.Cmd {
	name := getRg()
	if name == "" {
		return nil
	}
	return rgSearchCmd(ctx, name, opts)
}

// rgSearchCmd owns every ripgrep flag: the model's pattern and path always
// land after -e and --, where they cannot be interpreted as options.
func rgSearchCmd(ctx context.Context, name string, opts searchOptions) *exec.Cmd {
	args := []string{"--json", "-H", "-n", "-0", "--hidden"}
	args = append(args, rgHeavyweightExcludes()...)
	if opts.Before > 0 {
		args = append(args, "-B", strconv.Itoa(opts.Before))
	}
	if opts.After > 0 {
		args = append(args, "-A", strconv.Itoa(opts.After))
	}
	switch opts.Case {
	case "sensitive":
		args = append(args, "-s")
	case "insensitive":
		args = append(args, "-i")
	case "", "smart":
		args = append(args, "--smart-case")
	}
	for _, g := range opts.Includes {
		if g != "" {
			args = append(args, "--glob", g)
		}
	}
	for _, g := range opts.Excludes {
		if g == "" {
			continue
		}
		if !strings.HasPrefix(g, "!") {
			g = "!" + g
		}
		args = append(args, "--glob", g)
	}
	for _, name := range []string{".gitignore", ".crushignore"} {
		ignorePath := filepath.Join(opts.Path, name)
		if _, err := os.Stat(ignorePath); err == nil {
			args = append(args, "--ignore-file", ignorePath)
		}
	}
	for _, ignoreFile := range opts.IgnoreFiles {
		args = append(args, "--ignore-file", ignoreFile)
	}
	// One file never contributes more than limit matches; the extra line
	// keeps the truncated flag accurate when one file has more.
	if opts.Limit > 0 {
		args = append(args, "--max-count", strconv.Itoa(opts.Limit+1))
	}
	args = append(args, "-e", opts.Pattern, "--", opts.Path)

	return exec.CommandContext(ctx, name, args...)
}
