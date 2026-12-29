package tools

import (
	"bufio"
	"bytes"
	"container/heap"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/x/ansi"
)

// maxRipgrepJSONLine bounds a single line of ripgrep's JSON output. Longer
// lines (e.g. matches inside huge minified files) are skipped instead of
// being buffered.
const maxRipgrepJSONLine = 32 * 1024 * 1024

// ripgrepCollector keeps the newest limit matches, ordered by file
// modification time, out of a ripgrep --json stream. It returns the same
// matches as stably sorting every match by modification time and keeping
// the first limit, but holds only O(limit) matches and files in memory.
//
// Ripgrep prints each file's matches together, so besides the kept files
// only the file currently being read is remembered, and each file is
// stat'ed once. A file whose matches reappear later in the stream after it
// was evicted or found unreadable is stat'ed again; it is still evicted,
// since the files that pushed it out are only ever replaced by better ones.
type ripgrepCollector struct {
	opts  searchOptions
	total int
	kept  int
	seen  int                     // Number of file groups created so far.
	files map[string]*rgFileGroup // Kept files, by path.
	cur   *rgFileGroup            // File of the previous event.
	heap  rgFileHeap
	stat  func(string) (os.FileInfo, error)
}

// rgFileGroup holds the kept matches and streaming context state of one file.
type rgFileGroup struct {
	path       string
	order      int // Order in which the file was first seen.
	modTime    time.Time
	statDone   bool
	unreadable bool // Stat failed, so its matches are ignored.
	evicted    bool // Dropped from the result; matches are only counted.
	matches    []grepMatch

	ring         []grepContextLine
	pendingMatch int
	pendingAfter int
}

// worse reports whether g sorts after o in the result: older files come
// later, and files with the same modification time keep their stream order.
func (g *rgFileGroup) worse(o *rgFileGroup) bool {
	if !g.modTime.Equal(o.modTime) {
		return g.modTime.Before(o.modTime)
	}
	return g.order > o.order
}

// rgFileHeap is a min-heap with the worst kept file at its root.
type rgFileHeap []*rgFileGroup

func (h rgFileHeap) Len() int           { return len(h) }
func (h rgFileHeap) Less(i, j int) bool { return h[i].worse(h[j]) }
func (h rgFileHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *rgFileHeap) Push(x any)        { *h = append(*h, x.(*rgFileGroup)) }

func (h *rgFileHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return g
}

func newRipgrepCollector(limit int, stat func(string) (os.FileInfo, error)) *ripgrepCollector {
	return newRipgrepCollectorWithOptions(searchOptions{Limit: limit}, stat)
}

func newRipgrepCollectorWithOptions(opts searchOptions, stat func(string) (os.FileInfo, error)) *ripgrepCollector {
	opts.Before = max(opts.Before, 0)
	opts.After = max(opts.After, 0)
	return &ripgrepCollector{
		opts:  opts,
		files: make(map[string]*rgFileGroup),
		stat:  stat,
	}
}

// readFrom consumes a ripgrep --json stream until EOF.
func (c *ripgrepCollector) readFrom(r io.Reader) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var buf []byte
	for {
		line, tooLong, err := readBoundedLine(br, buf[:0], maxRipgrepJSONLine)
		buf = line
		if !tooLong {
			c.addLine(bytes.TrimSpace(line))
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readBoundedLine reads one newline-terminated line into buf. A line
// longer than maxLen is consumed and discarded, and tooLong is set.
func readBoundedLine(r *bufio.Reader, buf []byte, maxLen int) ([]byte, bool, error) {
	tooLong := false
	for {
		frag, err := r.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(frag) > maxLen {
				tooLong = true
				buf = buf[:0]
			} else {
				buf = append(buf, frag...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, tooLong, err
	}
}

// addLine handles match and context events. Context lines are attached to
// the preceding match's after array and retained in a small ring for the
// next match's before array, matching the fork's original buffered parser.
func (c *ripgrepCollector) addLine(line []byte) {

	var evt ripgrepEvent
	if err := json.Unmarshal(line, &evt); err != nil {
		return
	}
	if evt.Type == "summary" {
		return
	}
	path := evt.Data.Path.Text
	if path == "" || (c.opts.Path != "" && fsext.SkipHeavyweightPath(c.opts.Path, path)) {
		return
	}

	switch evt.Type {
	case "begin":
		g := c.newGroup(path)
		c.cur = g
	case "end":
		if c.cur != nil && c.cur.path == path {
			c.cur.pendingAfter = 0
			c.cur.ring = nil
		}
	case "context":
		g := c.group(path)
		ctxLine := grepContextLine{
			lineNum: evt.Data.LineNumber,
			text:    truncateGrepLine(strings.TrimRight(evt.Data.Lines.Text, "\r\n")),
		}
		if g.pendingAfter > 0 && !g.evicted && g.pendingMatch >= 0 && g.pendingMatch < len(g.matches) {
			g.matches[g.pendingMatch].after = append(g.matches[g.pendingMatch].after, ctxLine)
			g.pendingAfter--
		}
		if c.opts.Before > 0 {
			g.ring = append(g.ring, ctxLine)
			if len(g.ring) > c.opts.Before {
				copy(g.ring, g.ring[len(g.ring)-c.opts.Before:])
				g.ring = g.ring[:c.opts.Before]
			}
		}
	case "match":
		if len(evt.Data.Submatches) == 0 {
			return
		}
		g := c.group(path)
		match := grepMatch{
			path:     path,
			lineNum:  evt.Data.LineNumber,
			charNum:  evt.Data.Submatches[0].Start + 1, // Ensure 1-based.
			lineText: truncateGrepLine(strings.TrimRight(evt.Data.Lines.Text, "\r\n")),
		}
		if c.opts.Before > 0 && len(g.ring) > 0 {
			match.before = append(match.before, g.ring...)
			g.ring = g.ring[:0]
		}
		// A new match ends the preceding match's after-context window.
		g.pendingAfter = 0
		matchIndex := len(g.matches)
		c.add(match)
		if !g.unreadable && !g.evicted && len(g.matches) > matchIndex {
			g.pendingMatch = matchIndex
			g.pendingAfter = c.opts.After
		}
	}
}

func (c *ripgrepCollector) add(m grepMatch) {
	g := c.group(m.path)
	if !g.statDone {
		g.statDone = true
		if fi, err := c.stat(m.path); err != nil {
			g.unreadable = true // Skip files we can't access.
		} else {
			g.modTime = fi.ModTime()
		}
	}
	if g.unreadable {
		return
	}
	c.total++
	// An evicted file already had at least limit better matches ahead of
	// it, and those are only ever replaced by better ones.
	if g.evicted {
		return
	}

	m.modTime = g.modTime
	if len(g.matches) == 0 {
		heap.Push(&c.heap, g)
		c.files[g.path] = g
	}
	g.matches = append(g.matches, m)
	c.kept++

	// Drop the worst files while the remaining ones still fill the limit.
	for c.heap.Len() > 0 && c.kept-len(c.heap[0].matches) >= c.opts.Limit {
		worst := heap.Pop(&c.heap).(*rgFileGroup)
		c.kept -= len(worst.matches)
		worst.matches = nil
		worst.evicted = true
		worst.pendingAfter = 0
		delete(c.files, worst.path)
	}
}

func (c *ripgrepCollector) newGroup(path string) *rgFileGroup {
	g := &rgFileGroup{path: path, order: c.seen, pendingMatch: -1}
	c.seen++
	return g
}

// group returns the group of the file at path, creating it when the file is
// neither kept nor the one currently being read. Stat'ing is deferred until
// the first match so context-only events do not incur filesystem work.
func (c *ripgrepCollector) group(path string) *rgFileGroup {
	if c.cur != nil && c.cur.path == path {
		return c.cur
	}
	g, ok := c.files[path]
	if !ok {
		g = c.newGroup(path)
	}
	c.cur = g
	return g
}

// results returns the kept matches, newest file first, and whether any
// matches were left out.
func (c *ripgrepCollector) results() ([]grepMatch, bool) {
	groups := slices.Clone(c.heap)
	slices.SortFunc(groups, func(a, b *rgFileGroup) int {
		switch {
		case b.worse(a):
			return -1
		case a.worse(b):
			return 1
		default:
			return 0
		}
	})

	matches := make([]grepMatch, 0, c.kept)
	for _, g := range groups {
		matches = append(matches, g.matches...)
	}
	limit := max(c.opts.Limit, 0)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, c.total > limit
}

// truncateGrepLine shortens a matched line to the width the grep tool
// displays, so oversized lines are not held in memory. A string's width
// never exceeds its length in bytes, so short lines skip measuring.
func truncateGrepLine(lineText string) string {
	if len(lineText) > maxGrepContentWidth && ansi.StringWidth(lineText) > maxGrepContentWidth {
		return ansi.Truncate(lineText, maxGrepContentWidth, "...")
	}
	return lineText
}
