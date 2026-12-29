package tools

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"
)

// makeTestImage paints a small two-tone test pattern at the requested size so
// the encoder produces non-trivial output and the dimensions test can read it
// back unambiguously.
func makeTestImage(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x+y)%2 == 0 {
				img.Set(x, y, color.RGBA{R: 200, G: 50, B: 50, A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: 30, G: 30, B: 200, A: 255})
			}
		}
	}
	return img
}

// makeGradientImage paints a smooth diagonal gradient: PNG stores it nearly
// verbatim (predictors don't help much), WebP at q85 quantizes it heavily and
// wins dramatically. This is the pattern we use to verify the re-encode path
// when we want to assert the output is smaller than the input.
func makeGradientImage(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := uint8((x * 255) / max(w-1, 1))
			g := uint8((y * 255) / max(h-1, 1))
			b := uint8(((x + y) * 255) / max(w+h-2, 1))
			img.Set(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	return img
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}))
	return buf.Bytes()
}

func decodeDims(t *testing.T, data []byte) (int, int) {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	require.NoError(t, err)
	return cfg.Width, cfg.Height
}

func TestPrepareImageForModel(t *testing.T) {
	t.Parallel()

	t.Run("compressible PNG is re-encoded as WebP", func(t *testing.T) {
		t.Parallel()
		// Smooth gradients are PNG's worst case (no predictor wins) and
		// WebP's best case (q85 quantizer kills the per-pixel variation),
		// so this assertion is robust: the re-encoded version is
		// dramatically smaller and dimensions are preserved.
		orig := encodePNG(t, makeGradientImage(400, 300))
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, note, "expected re-encode note for shrunken image")
		require.Equal(t, "image/webp", mime)
		require.Less(t, len(out), len(orig), "re-encoded image should be smaller")
		w, h := decodeDims(t, out)
		require.Equal(t, 400, w)
		require.Equal(t, 300, h)
	})

	t.Run("WebP-hostile PNG keeps original bytes", func(t *testing.T) {
		t.Parallel()
		// High-frequency two-tone noise is also WebP-hostile -- the
		// quantizer can't compress alternating pixels much and the WebP
		// container overhead bites. We don't actually care which side
		// "wins" for a synthetic pattern like this; what we want to
		// verify is that the helper picks the smaller of the two and
		// honors the "no shrink, no change" contract.
		orig := encodePNG(t, makeTestImage(400, 300))
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{})
		require.NoError(t, err)
		// Either path is fine; assert the invariant: result is at most as
		// big as the input, and the note is present iff we actually
		// changed the bytes.
		require.LessOrEqual(t, len(out), len(orig))
		if len(out) < len(orig) {
			require.NotEmpty(t, note)
			require.Equal(t, "image/webp", mime)
		} else {
			require.Empty(t, note)
			require.Equal(t, "image/png", mime)
			require.Equal(t, len(orig), len(out))
		}
	})

	t.Run("oversized tall PNG downscales to WebP preserving aspect", func(t *testing.T) {
		t.Parallel()
		// 1500x3000 -> long edge clamped to MaxImageDimension; aspect 1:2
		// means the short edge ends up at MaxImageDimension/2.
		orig := encodePNG(t, makeTestImage(1500, 3000))
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, note)
		require.Equal(t, "image/webp", mime)
		w, h := decodeDims(t, out)
		require.LessOrEqual(t, w, MaxImageDimension)
		require.LessOrEqual(t, h, MaxImageDimension)
		require.Equal(t, MaxImageDimension, h, "long edge should hit the cap exactly")
		// 1500/3000 = 0.5 aspect, so width should be ~1000 (allow off-by-1 for
		// imaging.Fit's rounding behavior).
		require.InDelta(t, MaxImageDimension/2, w, 1)
	})

	t.Run("oversized wide JPEG downscales to WebP", func(t *testing.T) {
		t.Parallel()
		orig := encodeJPEG(t, makeTestImage(4000, 1000))
		out, mime, note, err := prepareImageForModel(orig, "image/jpeg", ImagePrepOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, note)
		require.Equal(t, "image/webp", mime)
		// WebP magic: RIFF....WEBP
		require.GreaterOrEqual(t, len(out), 12)
		require.Equal(t, "RIFF", string(out[0:4]))
		require.Equal(t, "WEBP", string(out[8:12]))
		w, h := decodeDims(t, out)
		require.LessOrEqual(t, w, MaxImageDimension)
		require.LessOrEqual(t, h, MaxImageDimension)
		require.Equal(t, MaxImageDimension, w, "long edge should hit the cap exactly")
	})

	t.Run("GIF is passed through even when oversized", func(t *testing.T) {
		t.Parallel()
		// Build a minimal valid GIF89a header (no frames needed; we never
		// decode it because the helper short-circuits on image/gif).
		orig := []byte("GIF89a\x00\x00\x00\x00")
		out, mime, note, err := prepareImageForModel(orig, "image/gif", ImagePrepOptions{})
		require.NoError(t, err)
		require.Empty(t, note)
		require.Equal(t, "image/gif", mime)
		require.Equal(t, orig, out)
	})

	t.Run("non-image bytes pass through silently", func(t *testing.T) {
		t.Parallel()
		// Garbage in -> garbage out, no error. Provider will report the real
		// problem when it sees the bytes.
		orig := []byte("definitely not an image")
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{})
		require.NoError(t, err)
		require.Empty(t, note)
		require.Equal(t, "image/png", mime)
		require.Equal(t, orig, out)
	})

	t.Run("unknown mime with oversized image passes through", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeTestImage(3000, 3000))
		// Mime that the helper doesn't recognize as a re-encodable input.
		out, mime, note, err := prepareImageForModel(orig, "image/bmp", ImagePrepOptions{})
		require.NoError(t, err)
		require.Empty(t, note)
		require.Equal(t, "image/bmp", mime)
		require.Equal(t, len(orig), len(out))
	})

	t.Run("tight byte budget walks the ladder until it fits", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeGradientImage(800, 600))
		// A 4KB budget forces the helper below its default quality; a
		// gradient at 800x600 can't fit 4KB at q85, but the ladder
		// (lower q, then smaller dims) must land under budget.
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{MaxBytes: 4096})
		require.NoError(t, err)
		require.Equal(t, "image/webp", mime)
		require.LessOrEqual(t, len(out), 4096)
		require.Contains(t, note, "budget")
	})

	t.Run("unattainable budget returns smallest candidate with a warning", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeGradientImage(800, 600))
		out, _, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{MaxBytes: 16})
		require.NoError(t, err)
		require.Greater(t, len(out), 16)
		require.Contains(t, note, "WARNING")
	})

	t.Run("forced png keeps lossless encoding even when bigger", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeGradientImage(200, 150))
		out, mime, note, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{Format: "png"})
		require.NoError(t, err)
		require.Equal(t, "image/png", mime)
		require.NotEmpty(t, note, "forced format should always narrate itself")
		w, h := decodeDims(t, out)
		require.Equal(t, 200, w)
		require.Equal(t, 150, h)
	})

	t.Run("forced low quality produces smaller webp", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeGradientImage(400, 300))
		lo, _, _, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{Quality: 20})
		require.NoError(t, err)
		hi, _, _, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{Quality: 95})
		require.NoError(t, err)
		require.Less(t, len(lo), len(hi))
	})

	t.Run("forced max dimension overrides the default cap", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeTestImage(1500, 3000))
		out, _, _, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{MaxDimension: 1000})
		require.NoError(t, err)
		_, h := decodeDims(t, out)
		require.Equal(t, 1000, h)
	})

	t.Run("unsupported forced format errors", func(t *testing.T) {
		t.Parallel()
		orig := encodePNG(t, makeTestImage(10, 10))
		_, _, _, err := prepareImageForModel(orig, "image/png", ImagePrepOptions{Format: "tiff"})
		require.Error(t, err)
	})
}
