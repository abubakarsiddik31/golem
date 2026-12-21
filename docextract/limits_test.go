package docextract_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/abubakarsiddik31/golem/docextract"
)

// docxWithDeclaredSize builds a valid docx-shaped archive and rewrites
// the central directory's uncompressed size for word/document.xml. The
// compressed bytes stay tiny, so this exercises the declared-size check
// without allocating a real zip bomb.
func docxWithDeclaredSize(t *testing.T, declared uint32) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entry, err := writer.Create("word/document.xml")
	if err != nil {
		t.Fatalf("create entry: %v", err)
	}
	if _, err := entry.Write([]byte("<w:document/>")); err != nil {
		t.Fatalf("write entry: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	data := buffer.Bytes()
	central := bytes.Index(data, []byte("PK\x01\x02"))
	if central < 0 {
		t.Fatal("central directory header not found")
	}
	// The uncompressed size field is at offset 24 of the central header.
	binary.LittleEndian.PutUint32(data[central+24:central+28], declared)
	return data
}

func TestExtractBytesRejectsDeclaredOversizedEntry(t *testing.T) {
	data := docxWithDeclaredSize(t, uint32(docextract.DefaultMaxEntryBytes+1))
	_, err := docextract.ExtractBytes(context.Background(), data, "bomb.docx", docextract.Options{})
	var limitErr *docextract.DecompressionLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("ExtractBytes error = %v, want *docextract.DecompressionLimitError", err)
	}
	if limitErr.Entry != "word/document.xml" || limitErr.Total {
		t.Errorf("error = %+v, want a per-entry limit at word/document.xml", limitErr)
	}
	if limitErr.Limit != docextract.DefaultMaxEntryBytes {
		t.Errorf("Limit = %d, want %d", limitErr.Limit, docextract.DefaultMaxEntryBytes)
	}
}

func TestExtractBytesAcceptsArchiveWithinBudget(t *testing.T) {
	data := docxWithDeclaredSize(t, 13)
	doc, err := docextract.ExtractBytes(context.Background(), data, "small.docx", docextract.Options{})
	if err != nil {
		t.Fatalf("ExtractBytes error = %v", err)
	}
	if doc.Format != docextract.FormatDocx {
		t.Errorf("Format = %v, want %v", doc.Format, docextract.FormatDocx)
	}
}

const minimalODTContent = `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"/>`

// odtWithDeclaredSize builds a valid odt-shaped archive with a mimetype entry
// and rewrites the central directory's uncompressed size for content.xml.
func odtWithDeclaredSize(t *testing.T, declared uint32) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	mimeEntry, err := writer.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		t.Fatalf("create mimetype: %v", err)
	}
	if _, err := mimeEntry.Write([]byte("application/vnd.oasis.opendocument.text")); err != nil {
		t.Fatalf("write mimetype: %v", err)
	}
	entry, err := writer.Create("content.xml")
	if err != nil {
		t.Fatalf("create content.xml: %v", err)
	}
	if _, err := entry.Write([]byte(minimalODTContent)); err != nil {
		t.Fatalf("write content.xml: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	data := buffer.Bytes()
	// Locate the second central directory header (for content.xml).
	first := bytes.Index(data, []byte("PK\x01\x02"))
	if first < 0 {
		t.Fatal("first central directory header not found")
	}
	second := bytes.Index(data[first+4:], []byte("PK\x01\x02"))
	if second < 0 {
		t.Fatal("second central directory header not found")
	}
	central := first + 4 + second
	binary.LittleEndian.PutUint32(data[central+24:central+28], declared)
	return data
}

func TestExtractBytesODTRejectsDeclaredOversizedEntry(t *testing.T) {
	data := odtWithDeclaredSize(t, uint32(docextract.DefaultMaxEntryBytes+1))
	for _, filename := range []string{"bomb.odt", ""} {
		_, err := docextract.ExtractBytes(context.Background(), data, filename, docextract.Options{})
		var limitErr *docextract.DecompressionLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("ExtractBytes(%q) error = %v, want *docextract.DecompressionLimitError", filename, err)
		}
		if limitErr.Entry != "content.xml" || limitErr.Total {
			t.Errorf("ExtractBytes(%q) error = %+v, want per-entry limit at content.xml", filename, limitErr)
		}
		if limitErr.Limit != docextract.DefaultMaxEntryBytes {
			t.Errorf("ExtractBytes(%q) Limit = %d, want %d", filename, limitErr.Limit, docextract.DefaultMaxEntryBytes)
		}
	}
}

func TestExtractBytesODTAcceptsArchiveWithinBudget(t *testing.T) {
	data := odtWithDeclaredSize(t, uint32(len(minimalODTContent)))
	doc, err := docextract.ExtractBytes(context.Background(), data, "small.odt", docextract.Options{})
	if err != nil {
		t.Fatalf("ExtractBytes odt error = %v", err)
	}
	if doc.Format != docextract.FormatODT {
		t.Errorf("Format = %v, want %v", doc.Format, docextract.FormatODT)
	}
}

func TestExtractBytesODTRejectsDeclaredOversizedTotal(t *testing.T) {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	mimeEntry, err := writer.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		t.Fatalf("create mimetype: %v", err)
	}
	if _, err := mimeEntry.Write([]byte("application/vnd.oasis.opendocument.text")); err != nil {
		t.Fatalf("write mimetype: %v", err)
	}
	names := []string{"styles.xml", "meta.xml", "part1.xml", "part2.xml", "content.xml"}
	for _, name := range names {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := entry.Write([]byte(minimalODTContent)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	// Set each of the 5 XML entries to 60 MiB (each under 64 MiB, total 300 MiB > 256 MiB).
	data := buffer.Bytes()
	const perEntry = uint32(60 << 20)
	off := 0
	for i := 0; i <= len(names); i++ {
		idx := bytes.Index(data[off:], []byte("PK\x01\x02"))
		if idx < 0 {
			t.Fatalf("central header %d not found", i)
		}
		pos := off + idx
		if i > 0 { // skip mimetype
			binary.LittleEndian.PutUint32(data[pos+24:pos+28], perEntry)
		}
		off = pos + 4
	}

	_, err = docextract.ExtractBytes(context.Background(), data, "total-bomb.odt", docextract.Options{})
	var limitErr *docextract.DecompressionLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("ExtractBytes error = %v, want *docextract.DecompressionLimitError", err)
	}
	if !limitErr.Total || limitErr.Limit != docextract.DefaultMaxUncompressedBytes {
		t.Errorf("error = %+v, want archive total limit %d", limitErr, docextract.DefaultMaxUncompressedBytes)
	}
}
