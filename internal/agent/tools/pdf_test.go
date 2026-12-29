package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsPDF(t *testing.T) {
	cases := []struct {
		contentType string
		body        string
		want        bool
	}{
		{"application/pdf", "", true},
		{"application/pdf; charset=binary", "", true},
		{"text/html", "", false},
		{"", "%PDF-1.7 rest of file", true},
		{"application/octet-stream", "%PDF-1.4", true},
		{"text/plain", "not a pdf", false},
	}
	for _, c := range cases {
		if got := IsPDF(c.contentType, []byte(c.body)); got != c.want {
			t.Errorf("IsPDF(%q, %q) = %v, want %v", c.contentType, c.body, got, c.want)
		}
	}
}

func TestIsPDFFile(t *testing.T) {
	dir := t.TempDir()

	pdfByExt := filepath.Join(dir, "doc.pdf")
	if err := os.WriteFile(pdfByExt, []byte("anything"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsPDFFile(pdfByExt) {
		t.Error("IsPDFFile should accept .pdf extension")
	}

	pdfByMagic := filepath.Join(dir, "doc.bin")
	if err := os.WriteFile(pdfByMagic, []byte("%PDF-1.7 ..."), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsPDFFile(pdfByMagic) {
		t.Error("IsPDFFile should accept %PDF- magic")
	}

	notPDF := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(notPDF, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsPDFFile(notPDF) {
		t.Error("IsPDFFile should reject plain text")
	}
}

func TestExtractPDFText_Errors(t *testing.T) {
	if _, err := ExtractPDFText(nil); err == nil {
		t.Error("expected error for empty input")
	}
	if _, err := ExtractPDFText([]byte("this is not a pdf at all")); err == nil {
		t.Error("expected error for garbage input")
	}
}
