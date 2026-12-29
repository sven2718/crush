Fetch content from a URL (max {{ .MaxFetchSizeKB }}KB)
{{- if .Backend }}. Content is fetched server-side and returned as markdown by the configured backend ({{ .Backend }}).
{{- else }}, or download a URL directly to a local file with `file_path` (binary-safe, streaming, max 600s timeout); `file_path` overwrites without warning. Raw content as text, markdown, or html; no AI processing.{{ if .AgenticFetch }} For analysis use agentic_fetch.{{ end }}
For PDFs, use `mktemp(suffix=".pdf")`, `fetch` with that `file_path`, then `view` the same path for automatic text extraction with page markers.
{{- end }}
{{- if .GhAvailable }} For GitHub content when an exact repo, issue, or PR link is provided, use `gh` CLI in bash instead.{{- end }}
On documentation sites, a page's `.md` variant or `/llms.txt` often provides cleaner content when available.
