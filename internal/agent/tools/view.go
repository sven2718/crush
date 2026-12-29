package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/imagetype"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/skills"
	_ "golang.org/x/image/webp"
)

// maxImagePixels caps the decoded size of images accepted by the view tool.
const maxImagePixels int64 = 50_000_000

//go:embed view.md.tpl
var viewDescriptionTmpl []byte

var viewDescriptionTpl = template.Must(
	template.New("viewDescription").
		Parse(string(viewDescriptionTmpl)),
)

type viewDescriptionData struct {
	DefaultReadLimit int
	MaxViewSizeKB    int
}

func viewDescription(readLimit int) string {
	return renderTemplate(viewDescriptionTpl, viewDescriptionData{
		DefaultReadLimit: readLimit,
		MaxViewSizeKB:    MaxViewSize / 1024,
	})
}

type ViewParams struct {
	FilePath string `json:"file_path" description:"The path to the file to read"`
	Offset   int    `json:"offset,omitempty" description:"The line number to start reading from (0-based)"`
	Limit    int    `json:"limit,omitempty" description:"The number of lines to read"`
	// Image overrides apply only when the file is an image. By default
	// images are re-encoded as lossy WebP (long edge capped at 2000px,
	// byte budget MaxViewSize) so they always fit the provider's upload
	// slot; set these when the default packaging destroys detail you need.
	ImageFormat       string `json:"image_format,omitempty" description:"Force the encoding for image files: \"webp\" (default), \"png\" (lossless - use for pixel-exact checks), or \"jpeg\""`
	ImageQuality      int    `json:"image_quality,omitempty" description:"Lossy encoder quality 1-100 for image files (default 85); ignored for png"`
	ImageMaxDimension int    `json:"image_max_dimension,omitempty" description:"Long-edge pixel cap for image files (default 2000)"`
}

type ViewPermissionsParams struct {
	FilePath          string `json:"file_path"`
	Offset            int    `json:"offset"`
	Limit             int    `json:"limit"`
	ImageFormat       string `json:"image_format,omitempty"`
	ImageQuality      int    `json:"image_quality,omitempty"`
	ImageMaxDimension int    `json:"image_max_dimension,omitempty"`
}

type ViewResourceType string

// ViewContentTransformPDF marks ViewResponseMetadata.Content content
// that came from automatic PDF text extraction rather than a literal
// file read.
const ViewContentTransformPDF = "pdf-text-extraction"

const (
	ViewResourceUnset ViewResourceType = ""
	ViewResourceSkill ViewResourceType = "skill"
)

type ViewResponseMetadata struct {
	FilePath            string           `json:"file_path"`
	ResourceType        ViewResourceType `json:"resource_type,omitempty"`
	ResourceName        string           `json:"resource_name,omitempty"`
	ResourceDescription string           `json:"resource_description,omitempty"`
	// ContentTransform is non-empty when the returned content was derived
	// from the file rather than read literally - e.g. "pdf-text-extraction"
	// when a PDF was decoded to text server-side. Decode artifacts (garbled
	// runs, marked page failures) reflect the extractor's limits, not
	// necessarily the document.
	ContentTransform string `json:"content_transform,omitempty"`
	// Content is set only in sessions saved before the file text was kept
	// once, in the result content; use ViewFileContent to read it.
	Content string `json:"content,omitempty"`
}

const (
	ViewToolName = "view"
	// MaxViewSize caps the bytes returned by a single view call to keep
	// us from dumping a multi-MB blob into context unintentionally.
	// readTextFile enforces this on the actual content section (after
	// offset/limit are applied), so a giant file can still be sliced
	// safely.  Skill files render unbounded (see readDiskSkillFile and
	// the isSkillFile path).
	//
	// Fork divergence: upstream caps at 200KB; we run with 2MB because
	// our usual model line-up is high-context, high-cost reasoning
	// models where a 500KB-1MB generated file or NEWS_UPDATES.txt-scale
	// doc read is a normal operation, and forcing the agent to re-slice
	// burns a round-trip without saving meaningful budget.  This value
	// is mirrored by message.MaxToolResultBytes (the agent-wide truncator
	// in internal/message/content.go); keep them in sync if either moves
	// or view's advertised contract starts silently lying again.
	MaxViewSize      = 2 * 1024 * 1024 // 2MB
	MaxLineLength    = MaxViewSize
	DefaultReadLimit = 2000
	// maxImageReadBytes caps how many bytes we'll slurp off disk for an
	// image before the prepare pipeline runs. This is a memory-safety
	// rail, not an API constraint -- prepareImageForModel shrinks the
	// decoded image to fit MaxViewSize afterward, so source files well
	// over MaxViewSize are fine.
	maxImageReadBytes = 64 * 1024 * 1024
)

type contentTooLargeError struct {
	Size int
	Max  int
}

func (e contentTooLargeError) Error() string {
	return fmt.Sprintf("content section is too large (%d bytes). Maximum size is %d bytes", e.Size, e.Max)
}

// NewViewTool returns the view tool. readLimit is how many lines a read
// without a limit returns; zero means DefaultReadLimit.
func NewViewTool(
	lspManager *lsp.Manager,
	permissions permission.Service,
	filetracker filetracker.Service,
	skillTracker *skills.Tracker,
	workingDir string,
	readLimit int,
	skillsRoots ...string,
) fantasy.AgentTool {
	root := fsext.NewRoot(workingDir)
	readLimit = cmp.Or(readLimit, DefaultReadLimit)
	return fantasy.NewAgentTool(
		ViewToolName,
		viewDescription(readLimit),
		func(ctx context.Context, params ViewParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			// `isSubAgent` controls whether SKILL.md views emit the
			// "Loaded Skill" chat decoration.  For the main coder agent,
			// viewing a SKILL.md no longer counts as loading it - that's
			// the dedicated load_skill tool's job - so dressing a view
			// result up as a load would lie to the user reading the
			// scroll.  Sub-agents have no load_skill tool in their
			// AllowedTools, so for them a view still IS the only way to
			// bring a SKILL.md body into their session; the decoration
			// stays correct.  Detection is by session-ID format - see
			// session.CreateAgentToolSessionID for the canonical shape.
			sessionID := GetSessionFromContext(ctx)
			isSubAgent := isSubAgentSessionID(sessionID)

			// Handle skill URIs first. We prefer a matching user skill on disk so
			// `crush://skills/<name>/SKILL.md` still resolves to the effective
			// skill after a user override; otherwise we fall back to the embedded
			// builtin copy.
			if strings.HasPrefix(params.FilePath, skills.BuiltinPrefix) {
				resp, err := readSkillURI(params, skillTracker, skillsRoots, isSubAgent)
				return resp, err
			}

			// Handle relative paths
			filePath := filepathext.SmartJoin(workingDir, params.FilePath)

			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for accessing files outside working directory")
			}

			// Skill files are read without asking; anything else outside the working directory asks.
			realPath, inside := root.Resolve(filePath)
			isSkillFile := isInSkillsPath(realPath, skillsRoots)
			if !inside && !isSkillFile {
				granted, err := askOutside(ctx, permissions, permission.CreatePermissionRequest{
					// Key on the stable parent directory, as the service would
					// for an existing file, and narrow the grant to the file.
					Path:        filepath.Dir(realPath),
					GrantKey:    realPath,
					ToolCallID:  call.ID,
					ToolName:    ViewToolName,
					Action:      "read",
					Description: "Read file outside working directory: " + realPath,
					// The dialog shows FilePath, so name the file actually read, not a link to it.
					Params: ViewPermissionsParams{
						FilePath:          realPath,
						Offset:            params.Offset,
						Limit:             params.Limit,
						ImageFormat:       params.ImageFormat,
						ImageQuality:      params.ImageQuality,
						ImageMaxDimension: params.ImageMaxDimension,
					},
				})
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !granted {
					return NewPermissionDeniedResponse(), nil
				}
			}

			// Check if file exists
			fileInfo, err := os.Stat(realPath)
			if err != nil {
				if os.IsNotExist(err) {
					// Try to offer suggestions for similarly named files
					dir := filepath.Dir(filePath)
					base := filepath.Base(filePath)

					dirEntries, dirErr := os.ReadDir(dir)
					if dirErr == nil {
						var suggestions []string
						for _, entry := range dirEntries {
							if strings.Contains(strings.ToLower(entry.Name()), strings.ToLower(base)) ||
								strings.Contains(strings.ToLower(base), strings.ToLower(entry.Name())) {
								suggestions = append(suggestions, filepath.Join(dir, entry.Name()))
								if len(suggestions) >= 3 {
									break
								}
							}
						}

						if len(suggestions) > 0 {
							return fantasy.NewTextErrorResponse(fmt.Sprintf("File not found: %s\n\nDid you mean one of these?\n%s",
								filePath, strings.Join(suggestions, "\n"))), nil
						}
					}

					return fantasy.NewTextErrorResponse(fmt.Sprintf("File not found: %s", filePath)), nil
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to access file: %s", err)), nil
			}

			// Check if it's a directory
			if fileInfo.IsDir() {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", filePath)), nil
			}

			// Set default limit if not provided (no limit for SKILL.md files)
			if params.Limit <= 0 {
				if isSkillFile {
					params.Limit = 1000000 // Effectively no limit for skill files
				} else {
					params.Limit = readLimit
				}
			}

			isSupportedImage, mimeType := getImageMimeType(filePath)
			if isSupportedImage {
				// Guard against absurd reads (a 4GB "image" would OOM the
				// process long before any provider saw it); anything plausibly
				// viewable gets read and then massaged to fit the API slot.
				if fileInfo.Size() > maxImageReadBytes {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Image file is too large to read (%d bytes). Maximum readable size is %d bytes",
						fileInfo.Size(), maxImageReadBytes)), nil
				}
				if !GetSupportsImagesFromContext(ctx) {
					return UnsupportedMediaResponse(GetModelNameFromContext(ctx)), nil
				}

				switch params.ImageFormat {
				case "", "webp", "png", "jpeg":
				default:
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Invalid image_format %q (want webp, png, or jpeg)", params.ImageFormat)), nil
				}
				if params.ImageQuality < 0 || params.ImageQuality > 100 {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Invalid image_quality %d (want 1-100)", params.ImageQuality)), nil
				}
				if params.ImageMaxDimension < 0 {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Invalid image_max_dimension %d (want a positive pixel count)", params.ImageMaxDimension)), nil
				}

				imageData, readErr := readFile(ctx, realPath)
				if readErr != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to read image file: %s", readErr)), nil
				}

				// Some tools save files with a mismatched extension
				// (e.g. pinchtab writes JPEG bytes to a .png file).
				// Providers like Anthropic strictly validate the
				// media type against the base64 magic bytes and 400
				// on mismatch, so prefer the sniffed type whenever
				// it identifies a supported image format.
				mimeType = imagetype.Detect(imageData, mimeType)

				// A corrupt image that reaches the history is rejected by
				// the provider on every later request, so refuse it here.
				cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(imageData))
				if cfgErr != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Image file is corrupt or not a valid image: %s", cfgErr)), nil
				}
				// A tiny file can claim huge dimensions, so check them
				// before a full decode allocates the pixel buffer.
				if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Image dimensions %dx%d are invalid or too large. Maximum is %d pixels",
						cfg.Width, cfg.Height, maxImagePixels)), nil
				}
				if _, _, decodeErr := image.Decode(bytes.NewReader(imageData)); decodeErr != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Image file is corrupt or not a valid image: %s", decodeErr)), nil
				}

				// Default to lossy WebP for every image we hand the
				// model, not just oversized ones. The dominant 413/wedge
				// pattern in long sessions is cumulative bytes from many
				// small-enough PNGs, not single oversized images; see
				// prepareImageForModel for the full rationale.
				resizedData, resizedMime, note, resizeErr := prepareImageForModel(imageData, mimeType, ImagePrepOptions{
					Format:       params.ImageFormat,
					Quality:      params.ImageQuality,
					MaxDimension: params.ImageMaxDimension,
				})
				if resizeErr != nil {
					return fantasy.ToolResponse{}, fmt.Errorf("preparing image for model: %w", resizeErr)
				}
				resp := fantasy.NewImageResponse(resizedData, resizedMime)
				if note != "" {
					// Surface the resize/re-encode as the tool result's
					// text so the model and the session history both
					// record what happened.
					resp.Content = note
				} else if len(resizedData) > MaxViewSize {
					// The helper passes bytes through untouched when it
					// can't decode them; an over-budget blob like that
					// would just become a provider-side 413, so refuse it
					// here with a legible error instead.
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Image file is too large (%d bytes) and could not be decoded for compression (not a valid PNG/JPEG/WebP?)", len(resizedData))), nil
				}
				return resp, nil
			}

			// PDFs: extract the text server-side and present it as an
			// ordinary paged text document.  Without this, agents hit
			// "not valid UTF-8" walls exactly where answers usually live
			// (statements, reports, forms, fund documents).
			if IsPDFFile(filePath) {
				if fileInfo.Size() > maxPDFExtractBytes {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("PDF file is too large to extract (%d bytes). Maximum size is %d bytes",
						fileInfo.Size(), maxPDFExtractBytes)), nil
				}
				data, readErr := readFile(ctx, filePath)
				if readErr != nil {
					return fantasy.ToolResponse{}, fmt.Errorf("error reading PDF file: %w", readErr)
				}
				text, extractErr := ExtractPDFText(data)
				if extractErr != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Could not extract text from PDF: %v", extractErr)), nil
				}

				// Page the extracted text exactly like a text file.
				lines := strings.Split(text, "\n")
				if params.Offset >= len(lines) {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Offset %d is beyond end of extracted text (%d lines)", params.Offset, len(lines))), nil
				}
				end := len(lines)
				if params.Limit > 0 && params.Offset+params.Limit < end {
					end = params.Offset + params.Limit
				}
				content := strings.Join(lines[params.Offset:end], "\n")
				if len(content) > MaxViewSize {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Content section is too large (%d bytes). Maximum size is %d bytes",
						len(content), MaxViewSize)), nil
				}

				output := "<file decoded-from=\"pdf\">\n"
				output += addLineNumbers(content, params.Offset+1)
				if end < len(lines) {
					output += fmt.Sprintf("\n\n(Extracted text has more lines. Use 'offset' parameter to read beyond line %d)", end)
				}
				output += "\n</file>\n"
				filetracker.RecordRead(ctx, sessionID, filePath)

				meta := ViewResponseMetadata{
					FilePath:         filePath,
					Content:          content,
					ContentTransform: ViewContentTransformPDF,
				}
				return fantasy.WithResponseMetadata(
					fantasy.NewTextResponse(output),
					meta,
				), nil
			}

			// Read the file content
			maxContentSize := MaxViewSize
			if isSkillFile {
				maxContentSize = 0
			}
			content, hasMore, err := readTextFile(ctx, filePath, realPath, params.Offset, params.Limit, maxContentSize)
			if err != nil {
				var tooLarge contentTooLargeError
				if errors.As(err, &tooLarge) {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Content section is too large (%d bytes). Maximum size is %d bytes",
						tooLarge.Size, tooLarge.Max)), nil
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf("Failed to read file: %s", err)), nil
			}
			if !utf8.ValidString(content) {
				return fantasy.NewTextErrorResponse("File content is not valid UTF-8"), nil
			}

			// Nothing changed, so open the file for later calls without waiting.
			lspManager.OpenInBackground(filePath)
			output := viewOutput(content, params.Offset+1, hasMore)
			output += getDiagnostics(filePath, lspManager)
			filetracker.RecordRead(ctx, sessionID, filePath)

			meta := ViewResponseMetadata{FilePath: filePath}
			if isSkillFile && isSubAgent {
				if skill, err := skills.Parse(realPath); err == nil {
					meta.ResourceType = ViewResourceSkill
					meta.ResourceName = skill.Name
					meta.ResourceDescription = skill.Description
					if skillTracker != nil {
						skillTracker.MarkLoaded(skill.Name)
					}
				}
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				meta,
			), nil
		},
	)
}

// viewOutput wraps the numbered lines of content, which starts at line
// startLine, in the <file> tags ViewFileContent reads back.
func viewOutput(content string, startLine int, hasMore bool) string {
	output := "<file>\n" + addLineNumbers(content, startLine)
	if hasMore {
		output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
			startLine+strings.Count(content, "\n"))
	}
	return output + "\n</file>\n"
}

// ViewFileContent returns the file text a view result shows the user, and
// whether it found any: older sessions kept a copy in the metadata, newer
// ones only the numbered lines viewOutput writes. Otherwise it returns
// content as it is.
func ViewFileContent(content string, meta ViewResponseMetadata) (string, bool) {
	if meta.Content != "" {
		return meta.Content, true
	}
	body, ok := strings.CutPrefix(redact.StripNote(content), "<file>\n")
	if !ok {
		return content, false
	}
	var lines []string
	for line := range strings.SplitSeq(body, "\n") {
		num, text, ok := strings.Cut(line, "|")
		if !ok || strings.TrimLeft(num, " ") == "" || strings.Trim(num, " 0123456789") != "" {
			break
		}
		lines = append(lines, text)
	}
	// An empty file has no numbered lines; sessions with a metadata copy
	// showed the content as it is.
	if len(lines) == 0 {
		return content, false
	}
	return strings.Join(lines, "\n"), true
}

func addLineNumbers(content string, startLine int) string {
	if content == "" {
		return ""
	}

	lines := strings.Count(content, "\n") + 1
	// Numbers pad to six columns and are followed by a bar.
	width := max(len(strconv.Itoa(startLine+lines-1)), 6) + 1
	var b strings.Builder
	b.Grow(len(content) + lines*width)
	var num []byte
	for i := 0; ; i++ {
		line, rest, more := strings.Cut(content, "\n")
		num = strconv.AppendInt(num[:0], int64(startLine+i), 10)
		for range 6 - len(num) {
			b.WriteByte(' ')
		}
		b.Write(num)
		b.WriteByte('|')
		b.WriteString(strings.TrimSuffix(line, "\r"))
		if !more {
			break
		}
		b.WriteByte('\n')
		content = rest
	}
	return b.String()
}

func readTextFile(ctx context.Context, filePath, realPath string, offset, limit, maxContentSize int) (string, bool, error) {
	file, closeFile, err := openText(ctx, filePath, realPath)
	if err != nil {
		return "", false, err
	}
	defer closeFile()

	reader := bufio.NewReader(file)
	var pos int64
	skipped := 0
	for skipped < offset {
		frag, err := reader.ReadSlice('\n')
		pos += int64(len(frag))
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF {
				return "", false, nil
			}
			return "", false, err
		}
		skipped++
	}

	lines := make([]string, 0, min(limit, DefaultReadLimit))
	contentSize := 0

	end := redact.WindowEndSize(MaxLineLength)
	var buf []byte
	for len(lines) < limit {
		start := pos
		var n int
		var cut bool
		buf, n, cut, err = readLineEnds(reader, buf[:0], end)
		pos += int64(n)
		if err != nil && err != io.EOF {
			return "", false, err
		}
		lineText, showErr := shownLine(ctx, string(buf), cut, func() (string, error) {
			return readLineAt(file, start)
		})
		if showErr != nil {
			return "", false, showErr
		}
		projectedSize := contentSize + len(lineText)
		if len(lines) > 0 {
			projectedSize++
		}
		if maxContentSize > 0 && projectedSize > maxContentSize {
			return "", false, contentTooLargeError{Size: projectedSize, Max: maxContentSize}
		}
		contentSize = projectedSize
		lines = append(lines, lineText)
		if err == io.EOF {
			break
		}
	}

	// Peek one more line only when we filled the limit.
	hasMore := false
	if len(lines) == limit {
		_, peekErr := reader.Peek(1)
		hasMore = peekErr == nil
	}

	return strings.Join(lines, "\n"), hasMore, nil
}

// readLineEnds reads the next line of r into buf, without its line break,
// and returns how many bytes of r it took. Of a line longer than 2*end
// bytes it keeps only the first and last end, and reports it cut.
func readLineEnds(r *bufio.Reader, buf []byte, end int) ([]byte, int, bool, error) {
	n := 0
	for {
		frag, err := r.ReadSlice('\n')
		n += len(frag)
		buf = append(buf, frag...)
		// Drop the middle once it is longer than an end, but keep the two
		// bytes past the last end that may be a \r\n to trim.
		if len(buf) > 3*end+2 {
			buf = append(buf[:end], buf[len(buf)-end-2:]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		dropped := n - len(buf)
		buf = bytes.TrimSuffix(buf, []byte("\n"))
		buf = bytes.TrimSuffix(buf, []byte("\r"))
		if dropped+len(buf) <= 2*end {
			return buf, n, false, err
		}
		return append(buf[:end], buf[len(buf)-end:]...), n, true, err
	}
}

// shownLine is what view shows of a line readLineEnds returned: for a cut
// line its redacted head, or else the whole line, which whole rereads.
func shownLine(ctx context.Context, line string, cut bool, whole func() (string, error)) (string, error) {
	if cut {
		end := redact.WindowEndSize(MaxLineLength)
		if h, _, ok := redact.WindowEnds(ctx, line[:end], line[end:], MaxLineLength); ok {
			return strings.ToValidUTF8(h[:MaxLineLength], "") + "...", nil
		}
		var err error
		if line, err = whole(); err != nil {
			return "", err
		}
	}
	// Hide secrets before the cut can leave a piece of one too short to
	// recognize.
	if len(line) > MaxLineLength {
		line = redact.Window(ctx, line, MaxLineLength)
	}
	if len(line) > MaxLineLength {
		line = strings.ToValidUTF8(line[:MaxLineLength], "") + "..."
	}
	return line, nil
}

// readLineAt reads the whole line at off in f, without its line break.
func readLineAt(f io.ReaderAt, off int64) (string, error) {
	r := bufio.NewReader(io.NewSectionReader(f, off, math.MaxInt64-off))
	line, err := readLine(r, nil)
	if err != nil && err != io.EOF {
		return "", err
	}
	return string(line), nil
}

func getImageMimeType(filePath string) (bool, string) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		return true, "image/jpeg"
	case ".png":
		return true, "image/png"
	case ".gif":
		return true, "image/gif"
	case ".webp":
		return true, "image/webp"
	default:
		return false, ""
	}
}

// isSubAgentSessionID reports whether sessionID was minted for a nested
// sub-agent session. Keep this aligned with session.ParseAgentToolSessionID.
func isSubAgentSessionID(sessionID string) bool {
	parts := strings.Split(sessionID, "$$")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// isInSkillsPath reports whether the physical filePath is inside one of the physical skillsRoots pinned at load.
func isInSkillsPath(filePath string, skillsRoots []string) bool {
	for _, root := range skillsRoots {
		if fsext.HasPrefix(filePath, root) {
			return true
		}
	}
	return false
}

// readSkillURI resolves a crush://skills/... URI to the effective skill file.
// A user skill with the same name wins over the embedded builtin so the View
// tool matches the skill precedence described in the prompt.  `isSubAgent`
// gates the "Loaded Skill" chat decoration - see the top of the View tool
// callback for the rationale.
func readSkillURI(params ViewParams, skillTracker *skills.Tracker, skillsPaths []string, isSubAgent bool) (fantasy.ToolResponse, error) {
	if overridePath, ok := resolveUserSkillURI(params.FilePath, skillsPaths); ok {
		return readDiskSkillFile(params, overridePath, skillTracker, isSubAgent)
	}
	return readBuiltinFile(params, skillTracker, isSubAgent)
}

// resolveUserSkillURI maps a crush://skills/<name>/SKILL.md URI back to the
// winning user skill on disk, if one exists. We discover skills instead of
// guessing a directory layout so project-specific skills paths keep working.
func resolveUserSkillURI(skillURI string, skillsPaths []string) (string, bool) {
	skillName := filepath.Base(filepath.Dir(strings.TrimPrefix(skillURI, skills.BuiltinPrefix)))
	if skillName == "." || skillName == "" {
		return "", false
	}

	userSkills := skills.Deduplicate(skills.Discover(skillsPaths))
	for _, skill := range userSkills {
		if skill.Name == skillName {
			return skill.SkillFilePath, true
		}
	}
	return "", false
}

// readDiskSkillFile renders a skill from disk using the same unbounded read
// behavior as embedded skills.  See readSkillURI for `isSubAgent` semantics.
func readDiskSkillFile(params ViewParams, filePath string, skillTracker *skills.Tracker, isSubAgent bool) (fantasy.ToolResponse, error) {
	// Skill files render in full (no content-size cap, matching the
	// embedded-skill behavior); pass 0 to disable readTextFile's cap.
	content, hasMore, err := readTextFile(context.Background(), filePath, filePath, params.Offset, normalizedSkillLimit(params.Limit), 0)
	if err != nil {
		return fantasy.ToolResponse{}, fmt.Errorf("error reading skill file: %w", err)
	}
	if !utf8.ValidString(content) {
		return fantasy.NewTextErrorResponse("File content is not valid UTF-8"), nil
	}

	output := "<file>\n"
	output += addLineNumbers(content, params.Offset+1)
	if hasMore {
		output += fmt.Sprintf("\n\n(File has more lines. Use 'offset' parameter to read beyond line %d)",
			params.Offset+len(strings.Split(content, "\n")))
	}
	output += "\n</file>\n"

	meta := ViewResponseMetadata{
		FilePath: filePath,
	}
	if isSubAgent {
		if skill, err := skills.Parse(filePath); err == nil {
			meta.ResourceType = ViewResourceSkill
			meta.ResourceName = skill.Name
			meta.ResourceDescription = skill.Description
			if skillTracker != nil {
				skillTracker.MarkLoaded(skill.Name)
			}
		}
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(output),
		meta,
	), nil
}

// readBuiltinFile reads a file from the embedded builtin skills filesystem.
// See readSkillURI for `isSubAgent` semantics.
func readBuiltinFile(params ViewParams, skillTracker *skills.Tracker, isSubAgent bool) (fantasy.ToolResponse, error) {
	embeddedPath := "builtin/" + strings.TrimPrefix(params.FilePath, skills.BuiltinPrefix)
	builtinFS := skills.BuiltinFS()

	data, err := fs.ReadFile(builtinFS, embeddedPath)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("Builtin file not found: %s", params.FilePath)), nil
	}

	content := string(data)
	if !utf8.ValidString(content) {
		return fantasy.NewTextErrorResponse("File content is not valid UTF-8"), nil
	}

	limit := normalizedSkillLimit(params.Limit)

	lines := strings.Split(content, "\n")
	offset := min(params.Offset, len(lines))
	lines = lines[offset:]

	hasMore := len(lines) > limit
	if hasMore {
		lines = lines[:limit]
	}

	output := viewOutput(strings.Join(lines, "\n"), offset+1, hasMore)

	meta := ViewResponseMetadata{FilePath: params.FilePath}
	if isSubAgent {
		if skill, err := skills.ParseContent(data); err == nil {
			meta.ResourceType = ViewResourceSkill
			meta.ResourceName = skill.Name
			meta.ResourceDescription = skill.Description
			if skillTracker != nil {
				skillTracker.MarkLoaded(skill.Name)
			}
		}
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(output),
		meta,
	), nil
}

func normalizedSkillLimit(limit int) int {
	if limit <= 0 {
		return 1000000 // Effectively no limit for skill files.
	}
	return limit
}
