package docextract

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	odtMediaType = "application/vnd.oasis.opendocument.text"

	maxODTMimeProbeBytes     = 256
	maxODTManifestProbeBytes = 64 << 10
	maxODTSpaceRepeat        = 1024
	maxODTColRepeat          = 64
	maxODTColsPerRow         = 256
	defaultODTMaxRows        = 200
)

// isODTArchive reports whether a ZIP container identifies itself as
// OpenDocument Text (.odt) via its mimetype entry or META-INF/manifest.xml.
// Reads are strictly capped so an untrusted archive cannot inflate past a
// tiny probe budget during format detection.
func isODTArchive(mimetypeFile, manifestFile *zip.File) bool {
	if mimetypeFile != nil {
		rc, err := mimetypeFile.Open()
		if err != nil {
			return false
		}
		raw, err := io.ReadAll(io.LimitReader(rc, maxODTMimeProbeBytes))
		rc.Close()
		if err != nil {
			return false
		}
		return strings.TrimSpace(string(raw)) == odtMediaType
	}
	if manifestFile == nil {
		return false
	}
	rc, err := manifestFile.Open()
	if err != nil {
		return false
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, maxODTManifestProbeBytes))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "file-entry" {
			continue
		}
		var fullPath, mediaType string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "full-path":
				fullPath = a.Value
			case "media-type":
				mediaType = a.Value
			}
		}
		if fullPath == "/" {
			return strings.TrimSpace(mediaType) == odtMediaType
		}
	}
}

// extractODT extracts structured Markdown and an outline from an OpenDocument
// Text (.odt) archive.
func extractODT(src *zipSource, opts Options) (*Document, error) {
	var mimetypeFile, contentFile, stylesFile, metaFile *zip.File
	for _, f := range src.files {
		switch f.Name {
		case "mimetype":
			mimetypeFile = f
		case "content.xml":
			contentFile = f
		case "styles.xml":
			stylesFile = f
		case "meta.xml":
			metaFile = f
		}
	}

	if mimetypeFile != nil {
		rc, err := src.open(mimetypeFile)
		if err != nil {
			return nil, fmt.Errorf("docextract: open mimetype: %w", err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("docextract: read mimetype: %w", err)
		}
		if mime := strings.TrimSpace(string(raw)); mime != "" && mime != odtMediaType {
			return nil, fmt.Errorf("docextract: invalid odt: unsupported media type %q", mime)
		}
	}

	if contentFile == nil {
		return nil, fmt.Errorf("docextract: invalid odt: missing content.xml")
	}

	textStyles := make(map[string]odtTextStyle)
	paraParents := make(map[string]string)
	listStyles := make(map[string]map[int]odtListLevel)

	if stylesFile != nil {
		rc, err := src.open(stylesFile)
		if err != nil {
			if isDecompressionLimit(err) {
				return nil, fmt.Errorf("docextract: open styles.xml: %w", err)
			}
		} else {
			_ = parseODTStyles(xml.NewDecoder(rc), "", textStyles, paraParents, listStyles)
			rc.Close()
		}
	}

	metadata := make(map[string]string)
	if metaFile != nil {
		rc, err := src.open(metaFile)
		if err != nil {
			if isDecompressionLimit(err) {
				return nil, fmt.Errorf("docextract: open meta.xml: %w", err)
			}
		} else {
			parseODTMeta(rc, metadata)
			rc.Close()
		}
	}

	rc, err := src.open(contentFile)
	if err != nil {
		return nil, fmt.Errorf("docextract: open content.xml: %w", err)
	}
	defer rc.Close()

	doc, err := parseODTContent(rc, textStyles, paraParents, listStyles, metadata, opts)
	if err != nil {
		return nil, err
	}
	doc.Format = FormatODT
	return doc, nil
}

type odtTextStyle struct {
	parent    string
	hasBold   bool
	bold      bool
	hasItalic bool
	italic    bool
	hasStrike bool
	strike    bool
	hasCode   bool
	code      bool
}

type odtSpanStyle struct {
	bold   bool
	italic bool
	strike bool
	code   bool
}

type odtListLevel struct {
	ordered    bool
	startValue int
}

func resolveODTTextStyle(name string, styles map[string]odtTextStyle) odtTextStyle {
	if name == "" {
		return odtTextStyle{}
	}
	var chain []odtTextStyle
	seen := make(map[string]bool)
	cur := name
	for cur != "" && !seen[cur] && len(chain) < 16 {
		seen[cur] = true
		st, ok := styles[cur]
		if !ok {
			break
		}
		chain = append(chain, st)
		cur = st.parent
	}
	var merged odtTextStyle
	for i := len(chain) - 1; i >= 0; i-- {
		st := chain[i]
		if st.hasBold {
			merged.hasBold, merged.bold = true, st.bold
		}
		if st.hasItalic {
			merged.hasItalic, merged.italic = true, st.italic
		}
		if st.hasStrike {
			merged.hasStrike, merged.strike = true, st.strike
		}
		if st.hasCode {
			merged.hasCode, merged.code = true, st.code
		}
	}
	return merged
}

func mergeODTSpanStyle(base odtSpanStyle, delta odtTextStyle) odtSpanStyle {
	out := base
	if delta.hasBold {
		out.bold = delta.bold
	}
	if delta.hasItalic {
		out.italic = delta.italic
	}
	if delta.hasStrike {
		out.strike = delta.strike
	}
	if delta.hasCode {
		out.code = delta.code
	}
	return out
}

func applyODTTextProps(st *odtTextStyle, attrs []xml.Attr) {
	for _, a := range attrs {
		switch a.Name.Local {
		case "font-weight":
			v := strings.ToLower(strings.TrimSpace(a.Value))
			switch v {
			case "bold":
				st.hasBold, st.bold = true, true
			case "normal":
				st.hasBold, st.bold = true, false
			default:
				if w, err := strconv.Atoi(v); err == nil {
					st.hasBold, st.bold = true, w >= 600
				}
			}
		case "font-style":
			v := strings.ToLower(strings.TrimSpace(a.Value))
			switch v {
			case "italic", "oblique":
				st.hasItalic, st.italic = true, true
			case "normal":
				st.hasItalic, st.italic = true, false
			}
		case "text-line-through-style":
			v := strings.ToLower(strings.TrimSpace(a.Value))
			if v != "" {
				st.hasStrike, st.strike = true, v != "none"
			}
		case "font-name", "font-family":
			if isMonospaceFont(a.Value) {
				st.hasCode, st.code = true, true
			}
		}
	}
}

// parseODTStyles reads the optional styles file or one inline style section.
func parseODTStyles(dec *xml.Decoder, section string, textStyles map[string]odtTextStyle, paraParents map[string]string, listStyles map[string]map[int]odtListLevel) error {
	var (
		curStyleName string
		curStyle     odtTextStyle
		inTextStyle  bool
		curListName  string
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "style":
				var name, family, parent string
				for _, a := range el.Attr {
					switch a.Name.Local {
					case "name":
						name = a.Value
					case "family":
						family = a.Value
					case "parent-style-name":
						parent = a.Value
					}
				}
				if name != "" && family == "paragraph" && parent != "" {
					paraParents[name] = parent
				}
				if name != "" && (family == "" || family == "text") {
					curStyleName = name
					curStyle = odtTextStyle{parent: parent}
					inTextStyle = true
				}
			case "text-properties":
				if inTextStyle {
					applyODTTextProps(&curStyle, el.Attr)
				}
			case "list-style":
				for _, a := range el.Attr {
					if a.Name.Local == "name" {
						curListName = a.Value
					}
				}
				if curListName != "" && listStyles[curListName] == nil {
					listStyles[curListName] = make(map[int]odtListLevel)
				}
			case "list-level-style-number", "list-level-style-bullet", "list-level-style-image":
				if curListName != "" {
					recordODTListLevel(listStyles[curListName], el)
				}
			}
		case xml.EndElement:
			if el.Name.Local == section {
				return nil
			}
			switch el.Name.Local {
			case "style":
				if inTextStyle {
					textStyles[curStyleName] = curStyle
					inTextStyle = false
					curStyleName = ""
				}
			case "list-style":
				curListName = ""
			}
		}
	}
}

func recordODTListLevel(levels map[int]odtListLevel, el xml.StartElement) {
	lvl := 1
	startVal := 1
	for _, a := range el.Attr {
		switch a.Name.Local {
		case "level":
			if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
				lvl = n
			}
		case "start-value":
			if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
				startVal = n
			}
		}
	}
	levels[lvl] = odtListLevel{
		ordered:    el.Name.Local == "list-level-style-number",
		startValue: startVal,
	}
}

func parseODTMeta(r io.Reader, metadata map[string]string) {
	dec := xml.NewDecoder(r)
	var (
		field string
		buf   strings.Builder
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "title":
				field = "title"
				buf.Reset()
			case "creator":
				field = "author"
				buf.Reset()
			case "subject":
				field = "subject"
				buf.Reset()
			case "description":
				field = "description"
				buf.Reset()
			case "language":
				field = "language"
				buf.Reset()
			}
		case xml.CharData:
			if field != "" {
				buf.Write(el)
			}
		case xml.EndElement:
			if field != "" {
				if val := strings.TrimSpace(buf.String()); val != "" {
					metadata[field] = val
				}
				field = ""
				buf.Reset()
			}
		}
	}
}

type odtRun struct {
	text      string
	bold      bool
	italic    bool
	strike    bool
	code      bool
	hyperlink string
}

type odtParagraph struct {
	level      int
	runs       []odtRun
	spanStack  []odtSpanStyle
	linkStack  []string
	images     []string
	inFrame    bool
	hasImage   bool
	frameName  string
	frameTitle string
	frameDesc  string
	inSVGTitle bool
	inSVGDesc  bool
	svgBuf     strings.Builder
}

func (p *odtParagraph) appendText(txt string) {
	if txt == "" {
		return
	}
	var st odtSpanStyle
	if n := len(p.spanStack); n > 0 {
		st = p.spanStack[n-1]
	}
	var link string
	if n := len(p.linkStack); n > 0 {
		link = p.linkStack[n-1]
	}
	if n := len(p.runs); n > 0 {
		last := &p.runs[n-1]
		if last.bold == st.bold && last.italic == st.italic && last.strike == st.strike &&
			last.code == st.code && last.hyperlink == link {
			last.text += txt
			return
		}
	}
	p.runs = append(p.runs, odtRun{
		text:      txt,
		bold:      st.bold,
		italic:    st.italic,
		strike:    st.strike,
		code:      st.code,
		hyperlink: link,
	})
}

func (p *odtParagraph) text() string {
	var sb strings.Builder
	for _, r := range p.runs {
		if r.text == "" {
			continue
		}
		if strings.TrimSpace(r.text) == "" && r.hyperlink == "" {
			sb.WriteString(r.text)
			continue
		}
		sb.WriteString(formatMarkdownRun(r.text, r.bold, r.italic, r.strike, r.code, r.hyperlink))
	}
	return sb.String()
}

type odtListFrame struct {
	styleName     string
	tableDepth    int
	itemCount     int
	inItem        bool
	itemHasBlocks bool
}

type odtTableFrame struct {
	rows         [][]string
	curRow       []string
	curCell      strings.Builder
	cellRepeat   int
	rowRepeat    int
	inCell       bool
	pendingEmpty int
}

func (top *odtTableFrame) flushCell() {
	if !top.inCell {
		return
	}
	top.inCell = false
	val := strings.TrimSpace(top.curCell.String())
	top.curCell.Reset()
	rep := top.cellRepeat
	if rep <= 0 {
		rep = 1
	}
	top.cellRepeat = 1

	if val == "" {
		if top.pendingEmpty < maxODTColsPerRow {
			top.pendingEmpty += min(rep, maxODTColsPerRow-top.pendingEmpty)
		}
		return
	}

	// Materialize any preceding empty cells before adding a non-empty cell.
	for top.pendingEmpty > 0 && len(top.curRow) < maxODTColsPerRow {
		top.curRow = append(top.curRow, "")
		top.pendingEmpty--
	}
	top.pendingEmpty = 0

	if rep > maxODTColRepeat {
		rep = maxODTColRepeat
	}
	for i := 0; i < rep && len(top.curRow) < maxODTColsPerRow; i++ {
		top.curRow = append(top.curRow, val)
	}
}

func (top *odtTableFrame) flushRow(maxRows int) {
	row := top.curRow
	top.curRow = nil
	top.pendingEmpty = 0
	// Empty trailing cells are deferred until a nonempty cell arrives.
	if len(row) == 0 {
		return
	}
	repeats := min(top.rowRepeat, maxRows-len(top.rows), defaultODTMaxRows)
	// Rows are immutable after this point, including repeated copies.
	for range repeats {
		top.rows = append(top.rows, row)
	}
}

// Account for repeated cell text before rendering. A compact ODT can
// represent a much larger table than the XML byte count suggests.
func (top *odtTableFrame) chargeTable(remaining *int64) error {
	cols := 0
	for _, row := range top.rows {
		cols = max(cols, len(row))
	}
	// Include padding of shorter rows and the Markdown header separator.
	*remaining -= int64(len(top.rows))*int64(3*cols+2) + int64(6*cols+2)
	for _, row := range top.rows {
		for _, cell := range row {
			*remaining -= int64(len(cell) + strings.Count(cell, "|") + 3*strings.Count(cell, "\n"))
			if *remaining < 0 {
				return fmt.Errorf("docextract: expanded odt tables exceed %d bytes", DefaultMaxEntryBytes)
			}
		}
	}
	return nil
}

type odtBlock struct {
	text   string
	isList bool
}

func collapseODTWhitespace(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			if !inSpace {
				sb.WriteByte(' ')
				inSpace = true
			}
		default:
			sb.WriteByte(s[i])
			inSpace = false
		}
	}
	return sb.String()
}

func odtHeadingLevel(el xml.StartElement, isHeadingTag bool, paraParents map[string]string) int {
	var styleName string
	var outlineLevel int
	for _, a := range el.Attr {
		switch a.Name.Local {
		case "outline-level":
			if n, err := strconv.Atoi(strings.TrimSpace(a.Value)); err == nil && n > 0 {
				outlineLevel = n
			}
		case "style-name":
			styleName = a.Value
		}
	}
	if outlineLevel > 0 {
		if outlineLevel > 6 {
			return 6
		}
		return outlineLevel
	}
	seen := make(map[string]bool)
	for cur := styleName; cur != "" && !seen[cur] && len(seen) < 16; cur = paraParents[cur] {
		seen[cur] = true
		if lvl := headingLevelFromStyle(strings.ReplaceAll(cur, "_20_", " ")); lvl > 0 {
			return lvl
		}
	}
	if isHeadingTag {
		return 1
	}
	return 0
}

func parseODTContent(
	r io.Reader,
	textStyles map[string]odtTextStyle,
	paraParents map[string]string,
	listStyles map[string]map[int]odtListLevel,
	metadata map[string]string,
	opts Options,
) (*Document, error) {
	dec := xml.NewDecoder(r)

	maxRows := opts.MaxRowsPerSheet
	if maxRows <= 0 {
		maxRows = defaultODTMaxRows
	}

	var (
		blocks       []odtBlock
		outlineItems []OutlineItem
		title        string

		// Subtree skip counter for hidden/non-body elements
		skipDepth int

		// Body state stacks
		paraStack  []*odtParagraph
		listStack  []odtListFrame
		tableStack []*odtTableFrame
	)

	flushParagraph := func() {
		if len(paraStack) == 0 {
			return
		}
		p := paraStack[len(paraStack)-1]
		paraStack = paraStack[:len(paraStack)-1]

		trimmed := strings.TrimSpace(p.text())
		if trimmed == "" && len(p.images) == 0 {
			return
		}

		var (
			line   string
			isList bool
		)
		if p.level > 0 {
			line = strings.Repeat("#", p.level) + " " + trimmed
			outlineItems = append(outlineItems, OutlineItem{
				Level:    p.level,
				Title:    trimmed,
				Location: fmt.Sprintf("Heading %d", p.level),
			})
			if title == "" && p.level == 1 {
				title = trimmed
			}
		} else if len(listStack) > 0 && listStack[len(listStack)-1].inItem && listStack[len(listStack)-1].tableDepth == len(tableStack) {
			depth := len(listStack)
			indent := strings.Repeat("  ", depth-1)
			frame := &listStack[depth-1]
			isList = true
			if !frame.itemHasBlocks {
				frame.itemHasBlocks = true
				var lvl odtListLevel
				if stylesForList := listStyles[frame.styleName]; stylesForList != nil {
					lvl = stylesForList[depth]
				}
				if lvl.ordered {
					line = fmt.Sprintf("%s%d. %s", indent, frame.itemCount, trimmed)
				} else {
					line = indent + "- " + trimmed
				}
			} else {
				line = indent + "  " + trimmed
			}
		} else {
			line = trimmed
		}

		for _, imgLabel := range p.images {
			imgMd := fmt.Sprintf("![%s](image)", imgLabel)
			if line != "" {
				line += "\n\n" + imgMd
			} else {
				line = imgMd
			}
		}

		if len(tableStack) > 0 && tableStack[len(tableStack)-1].inCell {
			top := tableStack[len(tableStack)-1]
			if top.curCell.Len() > 0 {
				top.curCell.WriteString(" ")
			}
			top.curCell.WriteString(line)
			return
		}
		blocks = append(blocks, odtBlock{text: line, isList: isList})
	}

	tableBudget := DefaultMaxEntryBytes
	flushTable := func() error {
		if len(tableStack) == 0 {
			return nil
		}
		top := tableStack[len(tableStack)-1]
		tableStack = tableStack[:len(tableStack)-1]

		if err := top.chargeTable(&tableBudget); err != nil {
			return err
		}
		tblStr := renderMarkdownTable(top.rows)
		if tblStr == "" {
			return nil
		}
		if len(tableStack) > 0 && tableStack[len(tableStack)-1].inCell {
			parent := tableStack[len(tableStack)-1]
			if parent.curCell.Len() > 0 {
				parent.curCell.WriteString("<br>")
			}
			parent.curCell.WriteString(tblStr)
			return nil
		}
		blocks = append(blocks, odtBlock{text: tblStr})
		return nil
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("docextract: xml decode: %w", err)
		}

		switch el := tok.(type) {
		case xml.StartElement:
			name := el.Name.Local
			if skipDepth > 0 {
				skipDepth++
				continue
			}

			switch name {
			case "automatic-styles", "styles":
				if err := parseODTStyles(dec, name, textStyles, paraParents, listStyles); err != nil {
					return nil, fmt.Errorf("docextract: xml decode: %w", err)
				}
			case "tracked-changes", "annotation", "note", "binary-data", "forms",
				"scripts", "font-face-decls", "settings", "meta",
				"table-of-content-source", "index-source-styles",
				"alphabetical-index-source", "bibliography-source":
				skipDepth = 1
			case "table":
				tableStack = append(tableStack, &odtTableFrame{cellRepeat: 1, rowRepeat: 1})
			case "table-row":
				if len(tableStack) > 0 {
					top := tableStack[len(tableStack)-1]
					if len(top.rows) >= maxRows {
						skipDepth = 1
						continue
					}
					top.curRow = nil
					top.pendingEmpty = 0
					top.rowRepeat = 1
					for _, a := range el.Attr {
						if a.Name.Local == "number-rows-repeated" {
							if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
								top.rowRepeat = n
							}
						}
					}
				}
			case "table-cell", "covered-table-cell":
				if len(tableStack) > 0 {
					top := tableStack[len(tableStack)-1]
					top.curCell.Reset()
					top.inCell = true
					top.cellRepeat = 1
					for _, a := range el.Attr {
						if a.Name.Local == "number-columns-repeated" {
							if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
								top.cellRepeat = n
							}
						}
					}
				}
			case "list":
				var styleName string
				for _, a := range el.Attr {
					if a.Name.Local == "style-name" {
						styleName = a.Value
					}
				}
				if styleName == "" && len(listStack) > 0 {
					styleName = listStack[len(listStack)-1].styleName
				}
				listStack = append(listStack, odtListFrame{styleName: styleName, tableDepth: len(tableStack)})
			case "list-item", "list-header":
				if len(listStack) > 0 {
					depth := len(listStack)
					frame := &listStack[depth-1]
					frame.inItem = true
					frame.itemHasBlocks = false
					if name == "list-item" {
						var startVal int
						for _, a := range el.Attr {
							if a.Name.Local == "start-value" {
								if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
									startVal = n
								}
							}
						}
						if startVal > 0 {
							frame.itemCount = startVal
						} else if frame.itemCount == 0 {
							if stylesForList := listStyles[frame.styleName]; stylesForList != nil && stylesForList[depth].startValue > 0 {
								frame.itemCount = stylesForList[depth].startValue
							} else {
								frame.itemCount = 1
							}
						} else {
							frame.itemCount++
						}
					}
				}
			case "h":
				paraStack = append(paraStack, &odtParagraph{level: odtHeadingLevel(el, true, paraParents)})
			case "p":
				lvl := 0
				if len(listStack) == 0 && len(tableStack) == 0 {
					lvl = odtHeadingLevel(el, false, paraParents)
				}
				paraStack = append(paraStack, &odtParagraph{level: lvl})
			case "span":
				if len(paraStack) > 0 {
					p := paraStack[len(paraStack)-1]
					var base odtSpanStyle
					if len(p.spanStack) > 0 {
						base = p.spanStack[len(p.spanStack)-1]
					}
					var styleName string
					for _, a := range el.Attr {
						if a.Name.Local == "style-name" {
							styleName = a.Value
						}
					}
					p.spanStack = append(p.spanStack, mergeODTSpanStyle(base, resolveODTTextStyle(styleName, textStyles)))
				}
			case "a":
				if len(paraStack) > 0 {
					p := paraStack[len(paraStack)-1]
					var href string
					for _, a := range el.Attr {
						if a.Name.Local == "href" {
							href = a.Value
						}
					}
					p.linkStack = append(p.linkStack, href)
				}
			case "s":
				if len(paraStack) > 0 {
					count := 1
					hasCount := false
					for _, a := range el.Attr {
						if a.Name.Local == "c" {
							hasCount = true
							if n, err := strconv.Atoi(a.Value); err == nil {
								count = n
							} else {
								count = 0
							}
						}
					}
					if !hasCount || count > 0 {
						if count > maxODTSpaceRepeat {
							count = maxODTSpaceRepeat
						}
						paraStack[len(paraStack)-1].appendText(strings.Repeat(" ", count))
					}
				}
			case "tab":
				if len(paraStack) > 0 {
					paraStack[len(paraStack)-1].appendText("\t")
				}
			case "line-break":
				if len(paraStack) > 0 {
					paraStack[len(paraStack)-1].appendText("\n")
				}
			case "frame":
				if len(paraStack) > 0 {
					p := paraStack[len(paraStack)-1]
					p.inFrame = true
					p.hasImage = false
					p.frameName = ""
					p.frameTitle = ""
					p.frameDesc = ""
					for _, a := range el.Attr {
						if a.Name.Local == "name" {
							p.frameName = a.Value
						}
					}
				}
			case "image":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inFrame {
					paraStack[len(paraStack)-1].hasImage = true
				}
			case "title":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inFrame {
					p := paraStack[len(paraStack)-1]
					p.inSVGTitle = true
					p.svgBuf.Reset()
				}
			case "desc":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inFrame {
					p := paraStack[len(paraStack)-1]
					p.inSVGDesc = true
					p.svgBuf.Reset()
				}
			}

		case xml.EndElement:
			name := el.Name.Local
			if skipDepth > 0 {
				skipDepth--
				continue
			}

			switch name {
			case "table":
				if err := flushTable(); err != nil {
					return nil, err
				}
			case "table-row":
				if len(tableStack) > 0 {
					tableStack[len(tableStack)-1].flushRow(maxRows)
				}
			case "table-cell", "covered-table-cell":
				if len(tableStack) > 0 {
					tableStack[len(tableStack)-1].flushCell()
				}
			case "list":
				if len(listStack) > 0 {
					listStack = listStack[:len(listStack)-1]
				}
			case "list-item", "list-header":
				if len(listStack) > 0 {
					frame := &listStack[len(listStack)-1]
					frame.inItem = false
					frame.itemHasBlocks = false
				}
			case "h", "p":
				flushParagraph()
			case "span":
				if len(paraStack) > 0 {
					p := paraStack[len(paraStack)-1]
					if len(p.spanStack) > 0 {
						p.spanStack = p.spanStack[:len(p.spanStack)-1]
					}
				}
			case "a":
				if len(paraStack) > 0 {
					p := paraStack[len(paraStack)-1]
					if len(p.linkStack) > 0 {
						p.linkStack = p.linkStack[:len(p.linkStack)-1]
					}
				}
			case "title":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inSVGTitle {
					p := paraStack[len(paraStack)-1]
					p.inSVGTitle = false
					p.frameTitle = strings.TrimSpace(p.svgBuf.String())
					p.svgBuf.Reset()
				}
			case "desc":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inSVGDesc {
					p := paraStack[len(paraStack)-1]
					p.inSVGDesc = false
					p.frameDesc = strings.TrimSpace(p.svgBuf.String())
					p.svgBuf.Reset()
				}
			case "frame":
				if len(paraStack) > 0 && paraStack[len(paraStack)-1].inFrame {
					p := paraStack[len(paraStack)-1]
					if p.hasImage {
						label := p.frameDesc
						if label == "" {
							label = p.frameTitle
						}
						if label == "" {
							label = p.frameName
						}
						if label != "" {
							p.images = append(p.images, label)
						}
					}
					p.inFrame = false
					p.hasImage = false
				}
			}

		case xml.CharData:
			if skipDepth > 0 || len(paraStack) == 0 {
				continue
			}
			p := paraStack[len(paraStack)-1]
			if p.inSVGTitle || p.inSVGDesc {
				p.svgBuf.Write(el)
				continue
			}
			p.appendText(collapseODTWhitespace(string(el)))
		}
	}

	var sb strings.Builder
	for i, blk := range blocks {
		if i > 0 {
			if blk.isList && blocks[i-1].isList {
				sb.WriteString("\n")
			} else {
				sb.WriteString("\n\n")
			}
		}
		sb.WriteString(blk.text)
	}
	content := sb.String()

	if opts.Query != "" {
		filtered := extractSectionByQuery(content, opts.Query)
		if filtered != "" {
			content = filtered
		}
	}

	if title == "" {
		title = metadata["title"]
	}

	return &Document{
		Title:    title,
		Content:  content,
		Outline:  outlineItems,
		Metadata: metadata,
	}, nil
}
