package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// minimalPDF is a hand-rolled, spec-valid one-page PDF whose only text is
// "Hello PDF".  It gives the view tool's PDF branch a deterministic
// fixture without depending on external files.
const minimalPDFBase64 = "JVBERi0xLjQKMSAwIG9iago8PCAvVHlwZSAvQ2F0YWxvZyAvUGFnZXMgMiAwIFIgPj4KZW5kb2JqCjIgMCBvYmoKPDwgL1R5cGUgL1BhZ2VzIC9LaWRzIFszIDAgUl0gL0NvdW50IDEgPj4KZW5kb2JqCjMgMCBvYmoKPDwgL1R5cGUgL1BhZ2UgL1BhcmVudCAyIDAgUiAvTWVkaWFCb3ggWzAgMCA2MTIgNzkyXSAvUmVzb3VyY2VzIDw8IC9Gb250IDw8IC9GMSA0IDAgUiA+PiA+PiAvQ29udGVudHMgNSAwIFIgPj4KZW5kb2JqCjQgMCBvYmoKPDwgL1R5cGUgL0ZvbnQgL1N1YnR5cGUgL1R5cGUxIC9CYXNlRm9udCAvSGVsdmV0aWNhID4+CmVuZG9iago1IDAgb2JqCjw8IC9MZW5ndGggNDEgPj4Kc3RyZWFtCkJUIC9GMSAyNCBUZiAxMDAgNzAwIFRkIChIZWxsbyBQREYpIFRqIEVUCmVuZHN0cmVhbQplbmRvYmoKeHJlZgowIDYKMDAwMDAwMDAwMCA2NTUzNSBmIAowMDAwMDAwMDA5IDAwMDAwIG4gCjAwMDAwMDAwNTggMDAwMDAgbiAKMDAwMDAwMDExNSAwMDAwMCBuIAowMDAwMDAwMjQxIDAwMDAwIG4gCjAwMDAwMDAzMTEgMDAwMDAgbiAKdHJhaWxlcgo8PCAvU2l6ZSA2IC9Sb290IDEgMCBSID4+CnN0YXJ0eHJlZgo0MDIKJSVFT0YK"

func writeMinimalPDF(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(minimalPDFBase64)
	require.NoError(t, err)
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return path
}

func TestViewPDF_ExtractsTextAndMarksTransform(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	filePath := writeMinimalPDF(t, workingDir, "doc.pdf")

	tool := newViewToolForTest(t, workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	resp := runViewTool(t, tool, ctx, ViewParams{FilePath: filePath})

	require.False(t, resp.IsError)
	// The response must say, in-band, that this is decoded content -
	// the model only ever sees the text, not the metadata.
	require.Contains(t, resp.Content, `<file decoded-from="pdf">`)
	require.Contains(t, resp.Content, "Hello PDF")
	require.Contains(t, resp.Content, "=== Page 1 of 1 ===")

	// ...and the session-record metadata carries the same fact for
	// tooling that consumes it later.
	var meta ViewResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Equal(t, ViewContentTransformPDF, meta.ContentTransform)
}

func TestViewPDF_GarbageFileReportsError(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	filePath := filepath.Join(workingDir, "broken.pdf")
	require.NoError(t, os.WriteFile(filePath, []byte("this is not a pdf"), 0o644))

	tool := newViewToolForTest(t, workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	resp := runViewTool(t, tool, ctx, ViewParams{FilePath: filePath})

	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "Could not extract text from PDF")
}
