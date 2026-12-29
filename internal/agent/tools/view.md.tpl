Read a file by path with line numbers; supports offset and line limit (default {{ .DefaultReadLimit }}, max {{ .MaxViewSizeKB }}KB returned file content section); renders images (PNG, JPEG, GIF, WebP), re-encoding non-GIF formats to lossy WebP and downscaling any image whose long edge exceeds 2000 px so a long session can't bust provider request-size caps; use ls for directories.

<pdf>
Read PDFs directly with `view` before writing an extraction script. It extracts
text with page markers (`=== Page 3 of 12 ===`); `offset` and `limit` count
lines, not pages. PDFs up to 64 MiB; no page rendering or OCR. Garbled text
or broken table layout may be extraction artifacts.
</pdf>

<image_preparation>
Images of ANY file size are accepted: oversized sources are automatically
downscaled and/or re-compressed until they fit the API upload slot, and the
tool result's text says exactly what was done (dimensions, format, quality,
byte sizes). To override the default packaging, pass image_format ("png" for
lossless/pixel-exact checks, "jpeg"), image_quality (1-100), or
image_max_dimension (pixels).
</image_preparation>

<skill_uris>
`crush://skills/<name>/SKILL.md` resolves to the effective skill on
disk - a user override (under the configured skills paths) takes
precedence over the bundled builtin. Skill files render unbounded
(no MaxViewSize cap) so the model always sees the complete SKILL.md.
</skill_uris>

<slicing_large_files>
For files larger than the {{ .MaxViewSizeKB }}KB content cap, use offset
+ limit to slice. Lines longer than 2000 chars are truncated in the
rendered output; minified JSON / HTML / dataurls are still readable
in slices, but the model won't see the original line widths.
</slicing_large_files>
