package tools

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/itchyny/gojq"
)

// JsonToolName is the registered tool name.
const JsonToolName = "json"

//go:embed json.md
var jsonToolDescription string

// JsonParams are the parameters accepted by the json tool.
type JsonParams struct {
	Filter    string `json:"filter" description:"jq filter expression to apply to the JSON data"`
	File      string `json:"file" description:"Path to the JSON file to process"`
	WriteBack bool   `json:"write_back,omitempty" description:"If true, write the filtered result back to the file (requires write permission). Default: false (read-only)."`
}

// NewJsonTool creates a json tool that can read, filter, and optionally
// rewrite JSON files.  It wraps the pure-Go gojq library (the same one
// used by the shell builtin) so agents never need to deal with shell
// quoting of jq expressions.
func NewJsonTool(permissions permission.Service, workingDir string) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		JsonToolName,
		jsonToolDescription,
		func(ctx context.Context, params JsonParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Filter == "" {
				params.Filter = "."
			}
			if params.File == "" {
				return fantasy.NewTextErrorResponse("file parameter is required"), nil
			}

			filePath := filepathext.SmartJoin(workingDir, params.File)

			// Read and parse the input file.
			data, err := os.ReadFile(filePath)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to read file: %s", err)), nil
			}

			// Decode with UseNumber so integers beyond float64's exact range
			// (2^53) survive untouched.  gojq treats json.Number as a
			// first-class input type, and gojq.Marshal emits it verbatim, so an
			// untouched number round-trips bit-for-bit instead of being reparsed
			// as a float and reformatted.
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.UseNumber()
			var input any
			if err := dec.Decode(&input); err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid JSON: %s", err)), nil
			}

			// Parse and compile the jq filter.
			query, err := gojq.Parse(params.Filter)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("jq parse error: %s", err)), nil
			}

			code, err := gojq.Compile(query)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("jq compile error: %s", err)), nil
			}

			// Run the filter, collecting all output values.
			var results []any
			iter := code.Run(input)
			for {
				v, ok := iter.Next()
				if !ok {
					break
				}
				if err, isErr := v.(error); isErr {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("jq error: %s", err)), nil
				}
				results = append(results, v)
			}

			if len(results) == 0 {
				return fantasy.NewTextResponse("null"), nil
			}

			// Format the output.  A single result gets pretty-printed JSON;
			// multiple results (from a generator) are separated by newlines.
			var output string
			if len(results) == 1 {
				output, err = formatJsonValue(results[0])
			} else {
				var parts []string
				for _, r := range results {
					s, e := formatJsonValue(r)
					if e != nil {
						err = e
						break
					}
					parts = append(parts, s)
				}
				output = joinLines(parts)
			}
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to format output: %w", err)
			}

			// In read-only mode, return the formatted result.
			if !params.WriteBack {
				return fantasy.NewTextResponse(output), nil
			}

			// Write-back mode: request permission, then overwrite the file.
			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for write-back")
			}

			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:  sessionID,
					Path:       fsext.PathOrPrefix(filePath, workingDir),
					ToolCallID: call.ID,
					ToolName:   JsonToolName,
					Action:     "write",
					Description: fmt.Sprintf("Apply jq filter and write back to %s",
						filepath.Base(filePath)),
					Params: params,
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return NewPermissionDeniedResponse(), nil
			}

			// Serialize the result back to JSON.  Two properties matter for a
			// surgical edit of a hand- or editor-authored file (e.g. a .vsnb
			// notebook):
			//
			//   1. jq-flavored escaping.  gojq.Marshal leaves '<', '>', '&'
			//      (and U+2028/2029) unescaped, matching the jq command and the
			//      original file; encoding/json would turn them into \u003c etc.
			//   2. stable key order.  gojq operates on Go maps, so both gojq and
			//      encoding/json emit object keys alphabetically.  We instead
			//      drive key order from the *original* file, so an in-place edit
			//      (.foo = x, |=) reproduces the file's layout and yields a
			//      minimal diff.  Keys the filter newly introduced are appended
			//      in sorted order.
			//
			// encodeOrdered builds compact bytes with the right escaping and key
			// order; json.Indent then adds whitespace without touching string
			// contents, so the escaping survives the pretty-print.
			var compact bytes.Buffer
			if len(results) == 1 {
				// A single result is the common case (an in-place transform of
				// the whole document); use the original as an ordering template.
				tmpl, perr := parseOrdered(data)
				if perr != nil {
					tmpl = nil // degrade to sorted keys rather than fail
				}
				err = encodeOrdered(&compact, results[0], tmpl)
			} else {
				// Multiple outputs become a JSON array; there is no single
				// original value to template against, so keys sort.
				err = encodeOrdered(&compact, results, nil)
			}
			if err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to serialize result: %w", err)
			}

			var outBuf bytes.Buffer
			if err := json.Indent(&outBuf, compact.Bytes(), "", " "); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to format result: %w", err)
			}
			outBytes := append(outBuf.Bytes(), '\n')

			// Honor the file's existing EOL style (or the .gitattributes
			// declaration) so write-back doesn't silently re-encode line
			// endings.
			eolStyle := fsext.ResolveEOLForWrite(filePath, outBytes)
			jsonOutput := fsext.ApplyEOL(string(outBytes), eolStyle)

			if err := os.WriteFile(filePath, []byte(jsonOutput), 0o644); err != nil {
				return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
			}

			return fantasy.NewTextResponse(
				fmt.Sprintf("Applied jq filter and wrote result back to %s", filePath)), nil
		},
	)
}

// formatJsonValue formats a single output value as pretty-printed JSON.
// Strings are returned without quotes (agents typically want the raw
// content of JSON string fields, not the JSON-encoded form).
func formatJsonValue(v any) (string, error) {
	switch val := v.(type) {
	case string:
		// Return the raw string for readability — agents typically want
		// to see the unescaped content of JSON string fields.
		return val, nil
	case nil:
		return "null", nil
	case bool:
		if val {
			return "true", nil
		}
		return "false", nil
	default:
		// gojq.Marshal uses jq's escaping rules (no HTML escaping), so the
		// agent sees real '<'/'>'/'&' rather than \u003c noise.  json.Indent
		// pretty-prints without re-escaping.  Keys sort here, which is fine for
		// a read-only view.
		compact, err := gojq.Marshal(v)
		if err != nil {
			return "", err
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, compact, "", "  "); err != nil {
			return "", err
		}
		return pretty.String(), nil
	}
}

// orderedNode mirrors the *shape* of a parsed JSON value for the sole purpose
// of remembering object key order.  gojq returns plain Go maps, which lose the
// original ordering; we walk the original file's bytes into orderedNodes and
// use them as a layout template when re-encoding the filter's output.  Only the
// information needed for ordering is retained — scalar values are irrelevant
// and collapse to the zero node.
type orderedNode struct {
	kind  byte                    // '{', '[', or 0 for scalars
	keys  []string                // object key order (kind == '{')
	objs  map[string]*orderedNode // child templates by key (kind == '{')
	elems []*orderedNode          // element templates (kind == '[')
}

// parseOrdered decodes data into an orderedNode tree, preserving object key
// order via the streaming token API (json.Unmarshal into map[string]any would
// have thrown the order away).
func parseOrdered(data []byte) (*orderedNode, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return parseOrderedValue(dec)
}

func parseOrderedValue(dec *json.Decoder) (*orderedNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return &orderedNode{}, nil // scalar: token already consumed
	}
	switch delim {
	case '{':
		n := &orderedNode{kind: '{', objs: map[string]*orderedNode{}}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key := keyTok.(string)
			child, err := parseOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			n.keys = append(n.keys, key)
			n.objs[key] = child
		}
		_, err := dec.Token() // consume '}'
		return n, err
	case '[':
		n := &orderedNode{kind: '['}
		for dec.More() {
			child, err := parseOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			n.elems = append(n.elems, child)
		}
		_, err := dec.Token() // consume ']'
		return n, err
	default:
		return &orderedNode{}, nil
	}
}

// encodeOrdered writes v as compact JSON into buf.  Object keys present in tmpl
// are emitted in the template's order; keys the filter introduced are appended
// in sorted order so output stays deterministic.  Leaves (and any subtree with
// no matching template) go through gojq.Marshal, which gives jq-flavored
// escaping and number formatting.  A nil tmpl (or a tmpl whose kind disagrees
// with v) simply falls back to sorted keys.
func encodeOrdered(buf *bytes.Buffer, v any, tmpl *orderedNode) error {
	switch val := v.(type) {
	case map[string]any:
		buf.WriteByte('{')
		first := true
		emit := func(key string, child any, childTmpl *orderedNode) error {
			if !first {
				buf.WriteByte(',')
			}
			first = false
			kb, err := gojq.Marshal(key)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			return encodeOrdered(buf, child, childTmpl)
		}
		written := make(map[string]bool, len(val))
		if tmpl != nil && tmpl.kind == '{' {
			for _, k := range tmpl.keys {
				if cv, ok := val[k]; ok {
					if err := emit(k, cv, tmpl.objs[k]); err != nil {
						return err
					}
					written[k] = true
				}
			}
		}
		extra := make([]string, 0, len(val))
		for k := range val {
			if !written[k] {
				extra = append(extra, k)
			}
		}
		sort.Strings(extra)
		for _, k := range extra {
			if err := emit(k, val[k], nil); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, child := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			var childTmpl *orderedNode
			if tmpl != nil && tmpl.kind == '[' && i < len(tmpl.elems) {
				childTmpl = tmpl.elems[i]
			}
			if err := encodeOrdered(buf, child, childTmpl); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		b, err := gojq.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}
}

// joinLines joins string parts with newlines.
func joinLines(parts []string) string {
	result := ""
	for i, p := range parts {
		if i > 0 {
			result += "\n"
		}
		result += p
	}
	return result
}
