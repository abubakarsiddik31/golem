package docextract_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abubakarsiddik31/golem/docextract"
)

const odtMediaType = "application/vnd.oasis.opendocument.text"

func TestODTExtraction(t *testing.T) {
	odtData := buildSampleODT(t)

	doc, err := docextract.ExtractBytes(context.Background(), odtData, "report.odt", docextract.Options{})
	if err != nil {
		t.Fatalf("ExtractBytes odt: %v", err)
	}

	if doc.Format != docextract.FormatODT {
		t.Fatalf("doc.Format = %v, want odt", doc.Format)
	}
	if doc.Title != "Quarterly Report" {
		t.Errorf("doc.Title = %q, want %q", doc.Title, "Quarterly Report")
	}

	// Metadata from meta.xml
	if doc.Metadata["author"] != "Policy Team" {
		t.Errorf("metadata author = %q, want %q", doc.Metadata["author"], "Policy Team")
	}
	if doc.Metadata["subject"] != "Quarterly Results" {
		t.Errorf("metadata subject = %q, want %q", doc.Metadata["subject"], "Quarterly Results")
	}

	// Headings
	if !strings.Contains(doc.Content, "# Quarterly Report") {
		t.Errorf("content missing H1 '# Quarterly Report', got:\n%s", doc.Content)
	}
	if !strings.Contains(doc.Content, "## Financial Summary") {
		t.Errorf("content missing H2 '## Financial Summary', got:\n%s", doc.Content)
	}
	if !strings.Contains(doc.Content, "### Regional Breakdown") {
		t.Errorf("content missing H3 '### Regional Breakdown', got:\n%s", doc.Content)
	}

	// Inline formatting, hyperlinks, and explicit whitespace elements
	for _, want := range []string{
		"**strong growth**",
		"*record revenue*",
		"~~legacy tier~~",
		"`v2-api`",
		"[Public Filing](https://example.com/filing)",
		"ColA\tColB",
		"Alpha   Beta",
		"Line one\nLine two",
		"![Revenue Chart](image)",
	} {
		if !strings.Contains(doc.Content, want) {
			t.Errorf("content missing %q, got:\n%s", want, doc.Content)
		}
	}

	// Tracked deletions and margin annotations must not leak into body text
	for _, hidden := range []string{"DELETED_REVISION", "MARGIN_COMMENT", "Comment Author"} {
		if strings.Contains(doc.Content, hidden) {
			t.Errorf("content leaked %q, got:\n%s", hidden, doc.Content)
		}
	}

	// Nested bulleted and numbered lists
	for _, want := range []string{
		"- Revenue increased by 25%",
		"  - North America grew 30%",
		"    - Enterprise renewals hit 98%",
		"  - Europe grew 20%",
		"1. First milestone",
		"2. Second milestone",
	} {
		if !strings.Contains(doc.Content, want) {
			t.Errorf("content missing list line %q, got:\n%s", want, doc.Content)
		}
	}

	// Table with escaped pipe and repeated cells
	for _, want := range []string{
		"| Metric | Q1 | Q2 |",
		"| --- | --- | --- |",
		`| Revenue \| Net | $10M | $12.5M |`,
		"| Margin | 40% | 40% |",
	} {
		if !strings.Contains(doc.Content, want) {
			t.Errorf("content missing table line %q, got:\n%s", want, doc.Content)
		}
	}

	// Outline items
	if len(doc.Outline) != 3 {
		t.Fatalf("expected 3 outline items, got %d: %+v", len(doc.Outline), doc.Outline)
	}
	if doc.Outline[0].Title != "Quarterly Report" || doc.Outline[0].Level != 1 {
		t.Errorf("outline[0] = %+v, want Quarterly Report level 1", doc.Outline[0])
	}
	if doc.Outline[1].Title != "Financial Summary" || doc.Outline[1].Level != 2 {
		t.Errorf("outline[1] = %+v, want Financial Summary level 2", doc.Outline[1])
	}
	if doc.Outline[2].Title != "Regional Breakdown" || doc.Outline[2].Level != 3 {
		t.Errorf("outline[2] = %+v, want Regional Breakdown level 3", doc.Outline[2])
	}
	outlineStr := doc.RenderOutline()
	if !strings.Contains(outlineStr, "- Quarterly Report") || !strings.Contains(outlineStr, "  - Financial Summary") {
		t.Errorf("RenderOutline() unexpected:\n%s", outlineStr)
	}
}

func TestODTQueryFilteringAndNestedTable(t *testing.T) {
	odtData := buildSampleODT(t)

	doc, err := docextract.ExtractBytes(context.Background(), odtData, "report.odt", docextract.Options{
		Query: "Financial Summary",
	})
	if err != nil {
		t.Fatalf("ExtractBytes odt with query: %v", err)
	}
	if !strings.Contains(doc.Content, "## Financial Summary") {
		t.Errorf("content missing queried section, got:\n%s", doc.Content)
	}
	if strings.Contains(doc.Content, "# Quarterly Report") {
		t.Errorf("content should not contain preceding section, got:\n%s", doc.Content)
	}

	nested := buildNestedTableODT(t)
	nestedDoc, err := docextract.ExtractBytes(context.Background(), nested, "nested.odt", docextract.Options{})
	if err != nil {
		t.Fatalf("ExtractBytes odt nested table: %v", err)
	}
	if !strings.Contains(nestedDoc.Content, "| Outer Col 1 | Outer Col 2 |") {
		t.Errorf("missing outer table:\n%s", nestedDoc.Content)
	}
	if !strings.Contains(nestedDoc.Content, "Before nested table") || !strings.Contains(nestedDoc.Content, "Inner A") || !strings.Contains(nestedDoc.Content, "Inner B") {
		t.Errorf("missing inner table cells:\n%s", nestedDoc.Content)
	}
}

func TestODTDetectFormatExtensionAndMediaType(t *testing.T) {
	odtData := buildSampleODT(t)

	// Extension detection (case-insensitive)
	if got := docextract.DetectFormat(nil, "notes.odt"); got != docextract.FormatODT {
		t.Errorf("DetectFormat(.odt) = %q, want odt", got)
	}
	if got := docextract.DetectFormat(nil, "NOTES.ODT"); got != docextract.FormatODT {
		t.Errorf("DetectFormat(.ODT) = %q, want odt", got)
	}

	// Media-type detection via ZIP mimetype entry when filename gives no hint
	if got := docextract.DetectFormat(odtData, ""); got != docextract.FormatODT {
		t.Errorf("DetectFormat(odt bytes, empty name) = %q, want odt", got)
	}
	if got := docextract.DetectFormat(odtData, "upload.bin"); got != docextract.FormatODT {
		t.Errorf("DetectFormat(odt bytes, upload.bin) = %q, want odt", got)
	}

	// ExtractBytes without .odt extension must still route via media type
	doc, err := docextract.ExtractBytes(context.Background(), odtData, "upload.bin", docextract.Options{})
	if err != nil {
		t.Fatalf("ExtractBytes by media type: %v", err)
	}
	if doc.Format != docextract.FormatODT || !strings.Contains(doc.Content, "# Quarterly Report") {
		t.Errorf("unexpected result from media-type sniffing: format=%q content=%q", doc.Format, doc.Content)
	}

	// Media-type detection via META-INF/manifest.xml when mimetype entry is absent
	manifestOnly := buildODTZip(t, map[string]string{
		"META-INF/manifest.xml": `<?xml version="1.0" encoding="UTF-8"?>
<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0">
  <manifest:file-entry manifest:full-path="/" manifest:media-type="application/vnd.oasis.opendocument.text"/>
  <manifest:file-entry manifest:full-path="content.xml" manifest:media-type="text/xml"/>
</manifest:manifest>`,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">
  <office:body><office:text><text:p>From manifest only</text:p></office:text></office:body>
</office:document-content>`,
	})
	if got := docextract.DetectFormat(manifestOnly, ""); got != docextract.FormatODT {
		t.Errorf("DetectFormat(manifest-only odt) = %q, want odt", got)
	}

	// .ods and .odp must NOT be detected as .odt
	for _, tc := range []struct {
		name     string
		filename string
		mime     string
	}{
		{"ods", "sheet.ods", "application/vnd.oasis.opendocument.spreadsheet"},
		{"odp", "deck.odp", "application/vnd.oasis.opendocument.presentation"},
	} {
		data := buildODTZip(t, map[string]string{
			"mimetype":    tc.mime,
			"content.xml": `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"/>`,
		})
		if got := docextract.DetectFormat(data, tc.filename); got != docextract.FormatUnknown {
			t.Errorf("DetectFormat(%s, %q) = %q, want %q", tc.name, tc.filename, got, docextract.FormatUnknown)
		}
		if got := docextract.DetectFormat(data, ""); got != docextract.FormatUnknown {
			t.Errorf("DetectFormat(%s, empty) = %q, want %q", tc.name, got, docextract.FormatUnknown)
		}
	}
}

func TestODTErrorsAndRepeatCaps(t *testing.T) {
	// Malformed XML in content.xml must return an inspectable *xml.SyntaxError
	malformed := buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">
  <office:body><office:text><text:p>unclosed paragraph</text:h></office:text></office:body>
</office:document-content>`,
	})
	_, err := docextract.ExtractBytes(context.Background(), malformed, "bad.odt", docextract.Options{})
	if err == nil {
		t.Fatal("expected error for malformed content.xml, got nil")
	}
	var syntaxErr *xml.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("malformed XML error = %T (%v), want *xml.SyntaxError", err, err)
	}

	// Missing content.xml
	missingContent := buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
	})
	if _, err := docextract.ExtractBytes(context.Background(), missingContent, "missing.odt", docextract.Options{}); err == nil || !strings.Contains(err.Error(), "missing content.xml") {
		t.Fatalf("missing content.xml error = %v, want missing content.xml", err)
	}

	// Invalid zip bytes with .odt extension
	if _, err := docextract.ExtractBytes(context.Background(), []byte("not a zip"), "corrupt.odt", docextract.Options{}); err == nil {
		t.Fatal("expected error for non-zip .odt bytes")
	}

	// Non-ODT OpenDocument media type renamed to .odt must fail cleanly
	wrongMime := buildODTZip(t, map[string]string{
		"mimetype":    "application/vnd.oasis.opendocument.spreadsheet",
		"content.xml": `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"/>`,
	})
	if _, err := docextract.ExtractBytes(context.Background(), wrongMime, "sheet-renamed.odt", docextract.Options{}); err == nil || !strings.Contains(err.Error(), "unsupported media type") {
		t.Fatalf("wrong media type error = %v, want unsupported media type", err)
	}

	// Malicious huge repeat counts must stay bounded and never OOM
	hugeRepeats := buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0">
  <office:body><office:text>
    <text:p>A<text:s text:c="999999999"/>B</text:p>
    <table:table>
      <table:table-row table:number-rows-repeated="999999999">
        <table:table-cell table:number-columns-repeated="999999999"><text:p>X</text:p></table:table-cell>
      </table:table-row>
    </table:table>
  </office:text></office:body>
</office:document-content>`,
	})
	boundedDoc, err := docextract.ExtractBytes(context.Background(), hugeRepeats, "repeats.odt", docextract.Options{})
	if err != nil {
		t.Fatalf("bounded repeats failed: %v", err)
	}
	if !strings.Contains(boundedDoc.Content, "A") || !strings.Contains(boundedDoc.Content, "B") {
		t.Errorf("unexpected bounded output:\n%s", boundedDoc.Content)
	}
}

func TestODTToolIntegration(t *testing.T) {
	root := t.TempDir()
	odtData := buildSampleODT(t)
	if err := os.WriteFile(filepath.Join(root, "brief.odt"), odtData, 0o644); err != nil {
		t.Fatal(err)
	}

	toolInstance, err := docextract.New[struct{}](docextract.Config{Root: root})
	if err != nil {
		t.Fatalf("docextract.New: %v", err)
	}

	res, err := toolInstance.Exec(context.Background(), struct{}{}, json.RawMessage(`{"path": "brief.odt"}`))
	if err != nil {
		t.Fatalf("tool exec odt: %v", err)
	}
	if !strings.Contains(res.Text, "# Quarterly Report") || !strings.Contains(res.Text, "| Metric | Q1 | Q2 |") {
		t.Errorf("tool output unexpected:\n%s", res.Text)
	}

	resOutline, err := toolInstance.Exec(context.Background(), struct{}{}, json.RawMessage(`{"path": "brief.odt", "outline": true}`))
	if err != nil {
		t.Fatalf("tool exec odt outline: %v", err)
	}
	if !strings.Contains(resOutline.Text, "# Document Outline") || !strings.Contains(resOutline.Text, "Financial Summary") {
		t.Errorf("tool outline output unexpected:\n%s", resOutline.Text)
	}

	// Metadata fallback title, inherited Title paragraph style, and table inside list item
	edgeODT := buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
		"meta.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-meta xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <office:meta><dc:title>Meta Fallback</dc:title><dc:description>Summary</dc:description><dc:language>en</dc:language></office:meta>
</office:document-meta>`,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0"
  xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0">
  <office:automatic-styles>
    <style:style style:name="P_Sub" style:family="paragraph" style:parent-style-name="Subtitle"/>
  </office:automatic-styles>
  <office:body><office:text>
    <text:p text:style-name="P_Sub">Overview Section</text:p>
    <text:list>
      <text:list-item>
        <text:p>Item intro</text:p>
        <text:p>Item continuation</text:p>
        <table:table>
          <table:table-row>
            <table:table-cell><text:p>Key</text:p></table:table-cell>
            <table:table-cell><text:p>Val</text:p></table:table-cell>
          </table:table-row>
        </table:table>
      </text:list-item>
    </text:list>
  </office:text></office:body>
</office:document-content>`,
	})
	edgeDoc, err := docextract.ExtractBytes(context.Background(), edgeODT, "edge.odt", docextract.Options{})
	if err != nil {
		t.Fatalf("edge odt: %v", err)
	}
	if edgeDoc.Title != "Meta Fallback" {
		t.Errorf("Title = %q, want Meta Fallback", edgeDoc.Title)
	}
	if !strings.Contains(edgeDoc.Content, "## Overview Section") {
		t.Errorf("inherited Subtitle style missing:\n%s", edgeDoc.Content)
	}
	if !strings.Contains(edgeDoc.Content, "| Key | Val |") {
		t.Errorf("table inside list item should not have list bullets:\n%s", edgeDoc.Content)
	}
	if !strings.Contains(edgeDoc.Content, "- Item intro\n  Item continuation") {
		t.Errorf("multi-paragraph list item unexpected:\n%s", edgeDoc.Content)
	}
}

func buildODTZip(t testing.TB, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// Write mimetype first when present, matching ODF convention.
	if mime, ok := files["mimetype"]; ok {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(mime)); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if name == "mimetype" {
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildSampleODT(t testing.TB) []byte {
	t.Helper()
	return buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
		"META-INF/manifest.xml": `<?xml version="1.0" encoding="UTF-8"?>
<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0">
  <manifest:file-entry manifest:full-path="/" manifest:media-type="application/vnd.oasis.opendocument.text"/>
  <manifest:file-entry manifest:full-path="content.xml" manifest:media-type="text/xml"/>
  <manifest:file-entry manifest:full-path="styles.xml" manifest:media-type="text/xml"/>
  <manifest:file-entry manifest:full-path="meta.xml" manifest:media-type="text/xml"/>
</manifest:manifest>`,
		"meta.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-meta
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:dc="http://purl.org/dc/elements/1.1/">
  <office:meta>
    <dc:title>Metadata Fallback Title</dc:title>
    <dc:creator>Policy Team</dc:creator>
    <dc:subject>Quarterly Results</dc:subject>
  </office:meta>
</office:document-meta>`,
		"styles.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-styles
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0"
  xmlns:fo="urn:oasis:names:tc:opendocument:xmlns:xsl-fo-compatible:1.0">
  <office:styles>
    <style:style style:name="StrongBase" style:family="text">
      <style:text-properties fo:font-weight="bold"/>
    </style:style>
  </office:styles>
</office:document-styles>`,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0"
  xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0"
  xmlns:fo="urn:oasis:names:tc:opendocument:xmlns:xsl-fo-compatible:1.0"
  xmlns:xlink="http://www.w3.org/1999/xlink"
  xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
  xmlns:svg="urn:oasis:names:tc:opendocument:xmlns:svg-compatible:1.0"
  xmlns:dc="http://purl.org/dc/elements/1.1/">
  <office:automatic-styles>
    <style:style style:name="T_Bold" style:family="text" style:parent-style-name="StrongBase"/>
    <style:style style:name="T_Italic" style:family="text">
      <style:text-properties fo:font-style="italic"/>
    </style:style>
    <style:style style:name="T_Strike" style:family="text">
      <style:text-properties style:text-line-through-style="solid"/>
    </style:style>
    <style:style style:name="T_Code" style:family="text">
      <style:text-properties style:font-name="JetBrains Mono"/>
    </style:style>
    <text:list-style style:name="L_Bullet">
      <text:list-level-style-bullet text:level="1" text:bullet-char="•"/>
      <text:list-level-style-bullet text:level="2" text:bullet-char="◦"/>
      <text:list-level-style-bullet text:level="3" text:bullet-char="▪"/>
    </text:list-style>
    <text:list-style style:name="L_Number">
      <text:list-level-style-number text:level="1" style:num-format="1"/>
    </text:list-style>
  </office:automatic-styles>
  <office:body>
    <office:text>
      <text:tracked-changes>
        <text:changed-region text:id="ct1">
          <text:deletion><text:p>DELETED_REVISION</text:p></text:deletion>
        </text:changed-region>
      </text:tracked-changes>
      <text:h text:outline-level="1">Quarterly Report</text:h>
      <text:p>In this quarter we saw <text:span text:style-name="T_Bold">strong growth</text:span>, achieved <text:span text:style-name="T_Italic">record revenue</text:span>, retired <text:span text:style-name="T_Strike">legacy tier</text:span>, and shipped <text:span text:style-name="T_Code">v2-api</text:span>.<office:annotation><dc:creator>Comment Author</dc:creator><text:p>MARGIN_COMMENT</text:p></office:annotation></text:p>
      <text:p>See <text:a xlink:href="https://example.com/filing">Public Filing</text:a>. ColA<text:tab/>ColB. Alpha<text:s text:c="3"/>Beta.<text:line-break/>Line one<text:line-break/>Line two</text:p>
      <text:p><draw:frame draw:name="Chart1"><svg:desc>Revenue Chart</svg:desc><draw:image xlink:href="Pictures/chart.png"/></draw:frame></text:p>
      <text:list text:style-name="L_Bullet">
        <text:list-item>
          <text:p>Revenue increased by 25%</text:p>
          <text:list>
            <text:list-item>
              <text:p>North America grew 30%</text:p>
              <text:list>
                <text:list-item><text:p>Enterprise renewals hit 98%</text:p></text:list-item>
              </text:list>
            </text:list-item>
            <text:list-item><text:p>Europe grew 20%</text:p></text:list-item>
          </text:list>
        </text:list-item>
      </text:list>
      <text:list text:style-name="L_Number">
        <text:list-item><text:p>First milestone</text:p></text:list-item>
        <text:list-item><text:p>Second milestone</text:p></text:list-item>
      </text:list>
      <text:h text:outline-level="2">Financial Summary</text:h>
      <table:table table:name="Table1">
        <table:table-header-rows>
          <table:table-row>
            <table:table-cell><text:p>Metric</text:p></table:table-cell>
            <table:table-cell><text:p>Q1</text:p></table:table-cell>
            <table:table-cell><text:p>Q2</text:p></table:table-cell>
          </table:table-row>
        </table:table-header-rows>
        <table:table-row>
          <table:table-cell><text:p>Revenue | Net</text:p></table:table-cell>
          <table:table-cell><text:p>$10M</text:p></table:table-cell>
          <table:table-cell><text:p>$12.5M</text:p></table:table-cell>
        </table:table-row>
        <table:table-row>
          <table:table-cell><text:p>Margin</text:p></table:table-cell>
          <table:table-cell table:number-columns-repeated="2"><text:p>40%</text:p></table:table-cell>
        </table:table-row>
      </table:table>
      <text:h text:style-name="Heading_20_3">Regional Breakdown</text:h>
      <text:p>All regions met annual targets.</text:p>
    </office:text>
  </office:body>
</office:document-content>`,
	})
}

func buildNestedTableODT(t testing.TB) []byte {
	t.Helper()
	return buildODTZip(t, map[string]string{
		"mimetype": odtMediaType,
		"content.xml": `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content
  xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
  xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
  xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0">
  <office:body><office:text>
    <table:table>
      <table:table-row>
        <table:table-cell><text:p>Outer Col 1</text:p></table:table-cell>
        <table:table-cell><text:p>Outer Col 2</text:p></table:table-cell>
      </table:table-row>
      <table:table-row>
        <table:table-cell>
          <text:p>Before nested table</text:p>
          <table:table>
            <table:table-row>
              <table:table-cell><text:p>Inner A</text:p></table:table-cell>
              <table:table-cell><text:p>Inner B</text:p></table:table-cell>
            </table:table-row>
          </table:table>
        </table:table-cell>
        <table:table-cell><text:p>Outer Val 2</text:p></table:table-cell>
      </table:table-row>
    </table:table>
  </office:text></office:body>
</office:document-content>`,
	})
}

func TestODTTableRowLimit(t *testing.T) {
	data := buildNestedTableODT(t)
	doc, err := docextract.ExtractBytes(context.Background(), data, "nested.odt", docextract.Options{MaxRowsPerSheet: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Content, "Outer Col 1") || strings.Contains(doc.Content, "Outer Val 2") {
		t.Errorf("expected only the first row, got %q", doc.Content)
	}
}
