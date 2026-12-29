package tools

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif" // register GIF decoder so DecodeConfig can read GIF headers
	"image/jpeg"
	_ "image/jpeg" // register JPEG decoder
	"image/png"
	_ "image/png" // register PNG decoder
	"log/slog"

	"github.com/disintegration/imaging"
	"github.com/gen2brain/webp"
	_ "golang.org/x/image/webp" // register WebP decoder; gen2brain handles encoding
)

// MaxImageDimension is the cap (in pixels, per side) we enforce on any image
// we hand to the model.
//
// Anthropic rejects requests whose images exceed 2000x2000 pixels when the
// request contains many images at once -- the common case in tool-driven
// sessions, where a vision-enabled agent typically views several
// pages/screenshots per turn. The API surfaces this as
//
//	messages.N.content.M.image.source.base64.data: At least one of the
//	image dimensions exceed max allowed size for many-image requests:
//	2000 pixels
//
// Once a tool result with an oversized image lands in the conversation
// history, every subsequent turn replays it and the session is wedged
// until the offending row is surgically removed from the SQLite store.
//
// OpenAI and Gemini accept images up to or beyond this size as well, so
// 2000 is the safe common ceiling. We treat it as a hard limit rather than
// trying to dispatch per-provider.
const MaxImageDimension = 2000

// WebPQuality is the quality factor we use when re-encoding images for
// the model. WebP at q85 is roughly visually equivalent to JPEG at q90,
// while being 25-35% smaller, and it supports alpha so transparent PNGs
// survive the round-trip.
//
// The dominant cost in tool-driven sessions is *cumulative* image bytes:
// a long session that views dozens of PDF pages or screenshots quickly
// approaches Anthropic's 32MB total-request cap. We deliberately err on
// the side of more compression here because the alternative is the
// session wedging entirely (see agent.MaxImagePayloadBytes).
const WebPQuality = 85

// ImagePrepOptions tunes how prepareImageForModel massages an image. The
// zero value is the default behavior: lossy WebP at WebPQuality, long edge
// capped at MaxImageDimension, output budget of MaxViewSize bytes.
//
// Format, Quality, and MaxDimension are agent-overridable (see the view
// tool's image_format / image_quality / image_max_dimension params) for
// cases where the default lossy-WebP packaging destroys information the
// agent actually needs -- e.g. pixel-exact font rendering checks want
// Format "png".
type ImagePrepOptions struct {
	// Format is "", "webp", "png", or "jpeg". "" defaults to "webp".
	Format string
	// Quality is the lossy encoder quality (1-100) for webp/jpeg.
	// 0 defaults to WebPQuality. Ignored for png.
	Quality int
	// MaxDimension caps the long edge in pixels. 0 defaults to
	// MaxImageDimension.
	MaxDimension int
	// MaxBytes is the output byte budget. When the first encode exceeds
	// it, the helper walks a ladder of lower qualities and then smaller
	// dimensions until the output fits. 0 defaults to MaxViewSize.
	MaxBytes int
}

func (o ImagePrepOptions) withDefaults() ImagePrepOptions {
	if o.Format == "" {
		o.Format = "webp"
	}
	if o.Quality == 0 {
		o.Quality = WebPQuality
	}
	if o.MaxDimension == 0 {
		o.MaxDimension = MaxImageDimension
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = MaxViewSize
	}
	return o
}

// encodeCandidate renders img in the requested format at the requested
// quality. PNG ignores quality.
func encodeCandidate(img image.Image, format string, quality int) ([]byte, error) {
	var buf bytes.Buffer
	switch format {
	case "webp":
		if err := webp.Encode(&buf, img, webp.Options{Quality: quality}); err != nil {
			return nil, fmt.Errorf("encoding image as WebP: %w", err)
		}
	case "png":
		if err := png.Encode(&buf, img); err != nil {
			return nil, fmt.Errorf("encoding image as PNG: %w", err)
		}
	case "jpeg":
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, fmt.Errorf("encoding image as JPEG: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported image format %q (want webp, png, or jpeg)", format)
	}
	return buf.Bytes(), nil
}

// prepareImageForModel returns a model-friendly encoding of the input
// image. Default behavior (zero opts) is lossy WebP at WebPQuality with a
// Lanczos downscale to fit inside MaxImageDimension. We re-encode
// unconditionally for JPEG/PNG/WebP inputs (not just oversized ones)
// because the dominant 413-error pattern is cumulative byte size from
// many *small-enough* PNGs, not single oversized images. PDF page
// screenshots in particular compress catastrophically as PNG and
// dramatically (5-10x) as WebP -- so always re-encoding is a much
// bigger win than only resizing the rare 2001-px outlier.
//
// When the first encode exceeds the byte budget (opts.MaxBytes, default
// MaxViewSize), the helper walks down a ladder of quality settings and
// then dimensions until the output fits, so an oversized source image is
// degraded gracefully instead of rejected. If nothing on the ladder fits,
// the smallest candidate is returned anyway -- an over-budget image is a
// provider warning, not a wedge.
//
// GIF is passed through unchanged: animated GIFs lose their animation
// under naive re-encoding, and the static-GIF case is rare enough not
// to warrant special handling here.
//
// On any unexpected condition (header that can't be parsed, unrecognized
// mime, etc.) the helper passes the data through unchanged and returns
// no error -- it is a best-effort optimizer, not a validator.
//
// Returns the (possibly new) bytes, the (possibly new) mime type, and a
// short human-readable note describing the change ("" if the helper
// kept the input bytes). The note is intended for the tool result's
// Content text so the model and the session history both see what
// happened.
func prepareImageForModel(data []byte, mimeType string, opts ImagePrepOptions) ([]byte, string, string, error) {
	if mimeType == "image/gif" {
		return data, mimeType, "", nil
	}

	// Only re-encode formats we recognize on the input side. Anything else
	// (e.g. image/bmp via a future MCP server) gets passed through unchanged
	// rather than silently re-typed.
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp":
		// proceed
	default:
		return data, mimeType, "", nil
	}

	opts = opts.withDefaults()
	formatForced := opts.Format != "webp" || opts.Quality != WebPQuality || opts.MaxDimension != MaxImageDimension

	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		// Couldn't even read the header. Don't second-guess the file --
		// pass it through and let the provider report whatever real problem
		// it sees.
		return data, mimeType, "", nil
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", "", fmt.Errorf("decoding %s for re-encode: %w", mimeType, err)
	}

	// Quality ladder: start at the requested quality, then walk down. The
	// dimension ladder engages only if no quality step fits the budget.
	qualityLadder := []int{opts.Quality}
	for _, q := range []int{60, 40, 20} {
		if q < opts.Quality {
			qualityLadder = append(qualityLadder, q)
		}
	}
	dimensionLadder := []int{opts.MaxDimension}
	for _, d := range []int{1600, 1200, 800, 512} {
		if d < opts.MaxDimension {
			dimensionLadder = append(dimensionLadder, d)
		}
	}

	// Walk (dimension, quality) pairs, dimensions outermost, until the
	// encode fits the byte budget. The first candidate corresponds to the
	// requested settings; later pairs only run when the budget demands it.
	var (
		best     []byte
		bestImg  image.Image
		bestQ    int
		overBy   int
		attempts int
	)
	for _, dimCap := range dimensionLadder {
		candidate := img
		if cfg.Width > dimCap || cfg.Height > dimCap {
			candidate = imaging.Fit(img, dimCap, dimCap, imaging.Lanczos)
		}
		for _, q := range qualityLadder {
			out, err := encodeCandidate(candidate, opts.Format, q)
			if err != nil {
				return nil, "", "", err
			}
			attempts++
			if best == nil || len(out) < len(best) {
				best, bestImg, bestQ = out, candidate, q
			}
			if len(out) <= opts.MaxBytes {
				overBy = 0
				goto fitted
			}
			overBy = len(out) - opts.MaxBytes
			// PNG has no quality knob; additional quality steps would
			// re-encode identical bytes, so skip straight to the next
			// dimension step.
			if opts.Format == "png" {
				break
			}
		}
	}

fitted:
	resized := bestImg.Bounds() != img.Bounds()
	outMime := "image/" + opts.Format

	// If our "optimization" made the file bigger (rare: tiny pre-compressed
	// PNGs, already-tight WebPs), keep the original. We only do this when
	// the original itself fits the budget and we weren't asked for a
	// specific format -- when the caller forced a format, honor it even
	// at a byte cost.
	if !formatForced && !resized && len(data) <= opts.MaxBytes && len(best) >= len(data) {
		return data, mimeType, "", nil
	}

	rb := bestImg.Bounds()
	note := fmt.Sprintf("Image prepared for the model: %dx%d %s, %d bytes -> %dx%d %s",
		cfg.Width, cfg.Height, mimeType, len(data), rb.Dx(), rb.Dy(), outMime)
	if opts.Format != "png" {
		note += fmt.Sprintf(" q=%d", bestQ)
	}
	note += fmt.Sprintf(", %d bytes", len(best))
	if attempts > 1 {
		note += fmt.Sprintf(" after %d encode attempts to fit the %d-byte budget", attempts, opts.MaxBytes)
	}
	if overBy > 0 {
		note += fmt.Sprintf("; WARNING: still %d bytes over budget (every ladder step exceeded it)", overBy)
	}
	note += "."

	slog.Info("prepared image for model",
		"orig_w", cfg.Width, "orig_h", cfg.Height,
		"new_w", rb.Dx(), "new_h", rb.Dy(),
		"orig_mime", mimeType, "new_mime", outMime,
		"orig_bytes", len(data), "new_bytes", len(best),
		"quality", bestQ, "attempts", attempts, "over_budget", overBy,
	)
	return best, outMime, note, nil
}
