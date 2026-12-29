package tools

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	pdf "github.com/AbdullahAlzariqi/pdf"
)

// maxPDFExtractBytes caps the PDF size we attempt to parse in-memory.  The
// extractor works on the whole byte slice, so this is mostly a guard
// against pathological multi-hundred-MB scans.
const maxPDFExtractBytes = 64 << 20 // 64MB

// pdfMagic is the file signature every PDF begins with.
const pdfMagic = "%PDF-"

// IsPDF reports whether the content type or the body's magic bytes
// identify a PDF document.  Servers are sloppy with Content-Type, so the
// magic check is the reliable half.
func IsPDF(contentType string, data []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "application/pdf") {
		return true
	}
	return bytes.HasPrefix(data, []byte(pdfMagic))
}

// IsPDFFile reports whether a path looks like a PDF, by extension or by
// sniffing the first bytes for the %PDF- magic.
func IsPDFFile(path string) bool {
	if strings.EqualFold(filepath.Ext(path), ".pdf") {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, len(pdfMagic))
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return string(head) == pdfMagic
}

// ExtractPDFText extracts readable text from a PDF, page by page, with
// page markers so an agent can cite locations and grep with context.
//
// The underlying library (AbdullahAlzariqi/pdf, a maintained fork of
// ledongthuc/pdf with better glyph spacing) is a pure-Go parser; it
// handles ordinary office-generated PDFs well but is known to error
// (and, on some malformed files, panic) on quirky inputs.  A page that
// fails to decode is marked in the output rather than failing the whole
// document; a document-level failure (or panic) comes back as an error.
func ExtractPDFText(data []byte) (text string, err error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty file")
	}
	if len(data) > maxPDFExtractBytes {
		return "", fmt.Errorf("PDF too large to extract in one pass (%d bytes, max %d)", len(data), maxPDFExtractBytes)
	}

	// Panic recovery: the parser walks untrusted content streams and has
	// panic paths on malformed input (observed on real-world files).
	defer func() {
		if r := recover(); r != nil {
			text = ""
			err = fmt.Errorf("PDF parser crashed on this file: %v", r)
		}
	}()

	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("failed to open PDF: %w", err)
	}

	numPage := reader.NumPage()
	var sb strings.Builder
	failedPages := 0
	for i := 1; i <= numPage; i++ {
		pageText, pageErr := extractPDFPageText(reader, i)
		fmt.Fprintf(&sb, "=== Page %d of %d ===\n", i, numPage)
		if pageErr != nil {
			fmt.Fprintf(&sb, "[text extraction failed for this page: %v]\n\n", pageErr)
			failedPages++
			continue
		}
		sb.WriteString(pageText)
		if !strings.HasSuffix(pageText, "\n") {
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}

	extracted := sb.String()
	// A PDF whose pages yield nothing but whitespace is almost always a
	// scanned document (image-only); say so explicitly so the agent knows
	// the file has no machine-readable text rather than concluding the
	// document is empty.
	if strings.TrimSpace(extracted) == "" || failedPages == numPage {
		if failedPages == numPage && numPage > 0 {
			return "", fmt.Errorf("text extraction failed on all %d pages", numPage)
		}
		return "", fmt.Errorf("no extractable text found; this is likely a scanned/image-only PDF")
	}
	return extracted, nil
}

// extractPDFPageText pulls the text of a single page, recovering from
// per-page panics so one malformed page doesn't sink the document.
func extractPDFPageText(reader *pdf.Reader, pageNum int) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text = ""
			err = fmt.Errorf("page parse panic: %v", r)
		}
	}()

	page := reader.Page(pageNum)
	if page.V.IsNull() {
		return "", fmt.Errorf("page %d not found", pageNum)
	}
	return page.GetPlainText(nil)
}

// SaveFetchedPDF writes a fetched PDF and its extracted text into dir,
// returning the paths of both files.  The text file gets a ".txt" suffix
// appended to the PDF's name so the pair sorts together in listings.
func SaveFetchedPDF(dir string, data []byte) (pdfPath, txtPath string, err error) {
	pdfFile, err := os.CreateTemp(dir, "page-*.pdf")
	if err != nil {
		return "", "", fmt.Errorf("failed to create PDF file: %w", err)
	}
	pdfPath = pdfFile.Name()
	if _, err := pdfFile.Write(data); err != nil {
		pdfFile.Close()
		return "", "", fmt.Errorf("failed to write PDF: %w", err)
	}
	if err := pdfFile.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close PDF file: %w", err)
	}

	text, extractErr := ExtractPDFText(data)
	if extractErr != nil {
		return pdfPath, "", extractErr
	}
	txtPath = pdfPath + ".txt"
	if err := os.WriteFile(txtPath, []byte(text), 0o644); err != nil {
		return pdfPath, "", fmt.Errorf("failed to write extracted text: %w", err)
	}
	return pdfPath, txtPath, nil
}
