Search the web; returns titles, URLs, and snippets.
{{- if .Backend }} Results come from the configured {{ .Backend }} backend.{{- end }}
Follow up with the fetch tool to get full page content.
{{- if .GhAvailable }} For GitHub searches when an exact repo name, issue, or link is provided, use `gh search` in bash instead.{{- end }}
