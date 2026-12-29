{{- if .Backend -}}
Research a topic, or answer questions about a specific URL's content, using the configured provider backend ({{ .Backend }}): the search/fetch/synthesize pass runs remotely on the provider's API and returns a synthesized answer with sources. Slower and costlier than fetch; use fetch for raw content or API responses. This tool cannot save PDFs or scrape pages to disk. To read a PDF yourself, use `fetch` with `file_path` if available, then `view` the saved PDF for automatic text extraction.
{{- else -}}
Fetch a URL or search the web using an AI subagent that can extract, summarize, and answer questions. Slower and costlier than fetch; use fetch for raw content or API responses. Handles PDFs (saves the file and extracts its text); use fetch with file_path to save binaries outright.

If a call runs long it moves to the background and returns a notice with a label; its result arrives later as a report under that label and wakes you, so carry on with anything that does not need it, then end your turn. Steer it with agent_send or stop it with agent_stop.
{{- end -}}
