package tools

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/charmbracelet/crush/internal/filetracker"
)

// stalenessNote compares a file's on-disk mod time against the session's
// last recorded view and returns a short advisory when the file looks
// unfamiliar: either never viewed this session, or changed underfoot since
// the last view.  The write proceeds regardless -- the note rides along in
// the tool result so the model can decide for itself whether a git diff
// sanity check is warranted.  Returns "" when the file is fresh relative
// to the last view.
func stalenessNote(ctx context.Context, tracker filetracker.Service, sessionID, filePath string, fileInfo os.FileInfo) string {
	lastRead := tracker.LastReadTime(ctx, sessionID, filePath)
	if lastRead.IsZero() {
		return fmt.Sprintf("note: %s had not been viewed in this session before this write. Applied anyway; sanity-check with git diff if its prior contents matter.", filePath)
	}
	if modTime := fileInfo.ModTime().Truncate(time.Second); modTime.After(lastRead) {
		return fmt.Sprintf("note: %s changed on disk after this session last viewed it (last view: %s, mod time: %s). Applied anyway; you may want to sanity-check with git diff before proceeding.",
			filePath, lastRead.Format(time.RFC3339), modTime.Format(time.RFC3339))
	}
	return ""
}
