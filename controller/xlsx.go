package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Indeks style Excel sesuai urutan <cellXfs> di xl/styles.xml.
const (
	styleText     = 0 // Teks normal rata kiri dengan border tipis
	styleHeader   = 1 // Header biru tua bold putih, rata tengah
	styleOK       = 2 // Badge hijau (ON_TIME, NORMAL, MATCH, ENROLLED)
	styleWarn     = 3 // Badge kuning (LATE, EARLY_LEAVE, COOLDOWN)
	styleErr      = 4 // Badge merah (MISMATCH, NO_FACE, OUT_OF_GEOFENCE, dll.)
	styleInt      = 5 // Bilangan bulat rata kanan (0)
	styleDec2     = 6 // Angka 2 desimal rata kanan (0.00)
	styleDec4     = 7 // Angka 4 desimal rata kanan (0.0000)
	styleCenter   = 8 // Teks rata tengah
)

// xlsxCell merepresentasikan 1 sel pada worksheet Excel.
type xlsxCell struct {
	Text    string
	Num     float64
	IsNum   bool
	StyleID int
}

// xlsxSheet merepresentasikan 1 tab lembar kerja (worksheet) di file .xlsx.
type xlsxSheet struct {
	Name    string
	Headers []string
	Rows    [][]xlsxCell
}

func textCell(s string, style int) xlsxCell {
	return xlsxCell{Text: s, StyleID: style}
}

func numCell(v float64, style int) xlsxCell {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return xlsxCell{Text: "-", StyleID: styleCenter}
	}
	return xlsxCell{Num: v, IsNum: true, StyleID: style}
}

func colIndexToLetters(col int) string {
	var buf [8]byte
	pos := len(buf)
	for col > 0 {
		col--
		pos--
		buf[pos] = byte('A' + (col % 26))
		col /= 26
	}
	return string(buf[pos:])
}

// sanitizeXMLString membuang karakter kontrol non-XML-1.0 dan melakukan XML escaping.
func sanitizeXMLString(s string) string {
	var clean strings.Builder
	clean.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' || r >= 0x20 {
			clean.WriteRune(r)
		}
	}
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(clean.String()))
	return out.String()
}

// sanitizeSheetName menjaga nama sheet valid sesuai aturan Excel (maks 31 karakter).
func sanitizeSheetName(name string) string {
	replacer := strings.NewReplacer("\\", "-", "/", "-", "?", "", "*", "", "[", "(", "]", ")", ":", "-")
	clean := strings.TrimSpace(replacer.Replace(name))
	if clean == "" {
		clean = "Sheet"
	}
	if utf8.RuneCountInString(clean) > 31 {
		runes := []rune(clean)
		clean = string(runes[:31])
	}
	return clean
}

// buildXLSXWorkbook membentuk file .xlsx standar ECMA-376 secara murni dengan stdlib Go (0 dependensi).
func buildXLSXWorkbook(sheets []xlsxSheet) ([]byte, error) {
	if len(sheets) == 0 {
		return nil, fmt.Errorf("at least one worksheet is required")
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	writePart := func(name string, content string) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write([]byte(content))
		return err
	}

	if err := writePart("[Content_Types].xml", buildContentTypesXML(len(sheets))); err != nil {
		return nil, err
	}
	if err := writePart("_rels/.rels", rootRelsXML); err != nil {
		return nil, err
	}
	if err := writePart("xl/workbook.xml", buildWorkbookXML(sheets)); err != nil {
		return nil, err
	}
	if err := writePart("xl/_rels/workbook.xml.rels", buildWorkbookRelsXML(len(sheets))); err != nil {
		return nil, err
	}
	if err := writePart("xl/styles.xml", stylesXML); err != nil {
		return nil, err
	}

	for idx, sheet := range sheets {
		partPath := fmt.Sprintf("xl/worksheets/sheet%d.xml", idx+1)
		if err := writePart(partPath, buildWorksheetXML(sheet)); err != nil {
			return nil, err
		}
	}

	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const rootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
</Relationships>`

func buildContentTypesXML(sheetCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	b.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	b.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	b.WriteString(`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>`)
	b.WriteString(`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	for i := 1; i <= sheetCount; i++ {
		fmt.Fprintf(&b, `<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, i)
	}
	b.WriteString(`</Types>`)
	return b.String()
}

func buildWorkbookXML(sheets []xlsxSheet) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
	b.WriteString(`<sheets>`)
	for i, s := range sheets {
		name := sanitizeXMLString(sanitizeSheetName(s.Name))
		fmt.Fprintf(&b, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, name, i+1, i+1)
	}
	b.WriteString(`</sheets></workbook>`)
	return b.String()
}

func buildWorkbookRelsXML(sheetCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i := 1; i <= sheetCount; i++ {
		fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i, i)
	}
	fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, sheetCount+1)
	b.WriteString(`</Relationships>`)
	return b.String()
}

// stylesXML mengikuti urutan wajib OpenXML (<numFmts>, <fonts>, <fills> dgn none+gray125, <borders>, <cellStyleXfs>, <cellXfs>).
const stylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <numFmts count="1">
    <numFmt numFmtId="164" formatCode="0.0000"/>
  </numFmts>
  <fonts count="5">
    <font><sz val="11"/><color rgb="FF0F172A"/><name val="Calibri"/></font>
    <font><b/><sz val="11"/><color rgb="FFFFFFFF"/><name val="Calibri"/></font>
    <font><b/><sz val="11"/><color rgb="FF166534"/><name val="Calibri"/></font>
    <font><b/><sz val="11"/><color rgb="FF92400E"/><name val="Calibri"/></font>
    <font><b/><sz val="11"/><color rgb="FF991B1B"/><name val="Calibri"/></font>
  </fonts>
  <fills count="6">
    <fill><patternFill patternType="none"/></fill>
    <fill><patternFill patternType="gray125"/></fill>
    <fill><patternFill patternType="solid"><fgColor rgb="FF1E3A8A"/><bgColor indexed="64"/></patternFill></fill>
    <fill><patternFill patternType="solid"><fgColor rgb="FFDCFCE7"/><bgColor indexed="64"/></patternFill></fill>
    <fill><patternFill patternType="solid"><fgColor rgb="FFFEF3C7"/><bgColor indexed="64"/></patternFill></fill>
    <fill><patternFill patternType="solid"><fgColor rgb="FFFEE2E2"/><bgColor indexed="64"/></patternFill></fill>
  </fills>
  <borders count="2">
    <border><left/><right/><top/><bottom/><diagonal/></border>
    <border>
      <left style="thin"><color rgb="FFCBD5E1"/></left>
      <right style="thin"><color rgb="FFCBD5E1"/></right>
      <top style="thin"><color rgb="FFCBD5E1"/></top>
      <bottom style="thin"><color rgb="FFCBD5E1"/></bottom>
      <diagonal/>
    </border>
  </borders>
  <cellStyleXfs count="1">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="0"/>
  </cellStyleXfs>
  <cellXfs count="9">
    <xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1" applyAlignment="1"><alignment horizontal="left" vertical="center"/></xf>
    <xf numFmtId="0" fontId="1" fillId="2" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center" wrapText="1"/></xf>
    <xf numFmtId="0" fontId="2" fillId="3" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>
    <xf numFmtId="0" fontId="3" fillId="4" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>
    <xf numFmtId="0" fontId="4" fillId="5" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>
    <xf numFmtId="1" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1" applyAlignment="1"><alignment horizontal="right" vertical="center"/></xf>
    <xf numFmtId="2" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1" applyAlignment="1"><alignment horizontal="right" vertical="center"/></xf>
    <xf numFmtId="164" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1" applyAlignment="1"><alignment horizontal="right" vertical="center"/></xf>
    <xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>
  </cellXfs>
  <cellStyles count="1">
    <cellStyle name="Normal" xfId="0" builtinId="0"/>
  </cellStyles>
</styleSheet>`

func buildWorksheetXML(sheet xlsxSheet) string {
	numCols := len(sheet.Headers)
	if numCols == 0 {
		numCols = 1
	}
	totalRows := len(sheet.Rows) + 1
	lastCol := colIndexToLetters(numCols)
	dimRef := fmt.Sprintf("A1:%s%d", lastCol, totalRows)

	// Hitung lebar kolom otomatis dari header & isi sel (min 11, max 38)
	colWidths := make([]float64, numCols)
	for i, h := range sheet.Headers {
		colWidths[i] = float64(utf8.RuneCountInString(h) + 4)
	}
	for _, row := range sheet.Rows {
		for i := 0; i < len(row) && i < numCols; i++ {
			var cellLen int
			if row[i].IsNum {
				cellLen = len(strconv.FormatFloat(row[i].Num, 'f', 2, 64)) + 3
			} else {
				cellLen = utf8.RuneCountInString(row[i].Text) + 3
			}
			if float64(cellLen) > colWidths[i] {
				colWidths[i] = float64(cellLen)
			}
		}
	}
	for i := range colWidths {
		if colWidths[i] < 11 {
			colWidths[i] = 11
		}
		if colWidths[i] > 38 {
			colWidths[i] = 38
		}
	}

	var b strings.Builder
	b.Grow(2048 + len(sheet.Rows)*256)

	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	fmt.Fprintf(&b, `<dimension ref="%s"/>`, dimRef)
	b.WriteString(`<sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>`)
	b.WriteString(`<sheetFormatPr defaultRowHeight="20"/>`)

	b.WriteString(`<cols>`)
	for i, w := range colWidths {
		fmt.Fprintf(&b, `<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, i+1, i+1, w)
	}
	b.WriteString(`</cols>`)

	b.WriteString(`<sheetData>`)

	// Baris 1: Header
	b.WriteString(`<row r="1" ht="26" customHeight="1">`)
	for cIdx, h := range sheet.Headers {
		ref := fmt.Sprintf("%s1", colIndexToLetters(cIdx+1))
		fmt.Fprintf(&b, `<c r="%s" s="%d" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, styleHeader, sanitizeXMLString(h))
	}
	b.WriteString(`</row>`)

	// Baris 2..N: Data
	for rIdx, row := range sheet.Rows {
		rowNum := rIdx + 2
		fmt.Fprintf(&b, `<row r="%d">`, rowNum)
		for cIdx, cell := range row {
			ref := fmt.Sprintf("%s%d", colIndexToLetters(cIdx+1), rowNum)
			if cell.IsNum {
				fmt.Fprintf(&b, `<c r="%s" s="%d"><v>%s</v></c>`, ref, cell.StyleID, strconv.FormatFloat(cell.Num, 'f', -1, 64))
			} else {
				fmt.Fprintf(&b, `<c r="%s" s="%d" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, cell.StyleID, sanitizeXMLString(cell.Text))
			}
		}
		b.WriteString(`</row>`)
	}

	b.WriteString(`</sheetData>`)
	fmt.Fprintf(&b, `<autoFilter ref="%s"/>`, dimRef)
	b.WriteString(`</worksheet>`)
	return b.String()
}
