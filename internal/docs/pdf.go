package docs

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/ledongthuc/pdf"
)

// The PDF library reports most problems by panicking, and a hostile file can
// make any parser loop or allocate without bound. Extraction therefore runs
// under recover() here, and the CLI runs it in a bounded child process (see
// isolate.go) so a pathological file cannot hang or exhaust the caller.

// ExtractPDF extracts the text layer of a PDF page by page, in process. Use it
// directly only in tests or inside the isolated child; everything else goes
// through Parse, which uses the isolated extractor when one is configured.
func ExtractPDF(name string, data []byte, lim Limits) (units []Unit, warnings []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			units, warnings = nil, nil
			err = classifyPDFError(name, fmt.Sprint(r))
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, classifyPDFError(name, err.Error())
	}
	n := r.NumPage()
	if n <= 0 {
		return nil, nil, errf(CodeMalformed, "%s has no pages", name)
	}
	if lim.PDFPages > 0 && n > lim.PDFPages {
		return nil, nil, errf(CodeTooLarge, "%s has %d pages; the limit is %d", name, n, lim.PDFPages)
	}
	var total int64
	var empty []int
	for i := 1; i <= n; i++ {
		p := r.Page(i)
		var lines []string
		if !p.V.IsNull() {
			lines = layoutPage(p.Content().Text)
		}
		u := Unit{Locator: Locator{Page: i}, Lines: lines}
		if strings.TrimSpace(u.Text()) == "" {
			u.Flags = append(u.Flags, "empty")
			u.Lines = nil
			empty = append(empty, i)
		}
		for _, l := range u.Lines {
			total += int64(len(l)) + 1
		}
		if lim.ExtractedBytes > 0 && total > lim.ExtractedBytes {
			return nil, nil, errf(CodeLimitExceeded, "%s has more than %s of text; split it into smaller files", name, humanBytes(lim.ExtractedBytes))
		}
		units = append(units, u)
	}
	if len(empty) > 0 && len(empty) < n {
		warnings = append(warnings, fmt.Sprintf("%d of %d pages have no text layer and are not searchable (%s)", len(empty), n, pageList(empty)))
	}
	return units, warnings, nil
}

// layoutPage rebuilds lines and word spaces from glyph positions. Many PDF
// producers (pdfTeX, Ghostscript) place words by coordinates instead of
// writing space characters, so concatenating glyphs alone runs words
// together. A vertical jump of more than half the font size starts a new
// line; a horizontal gap wider than 12% of the font size is a space.
func layoutPage(texts []pdf.Text) []string {
	var lines []string
	var b strings.Builder
	var lastX, lastY, lastSize float64
	first := true
	for _, t := range texts {
		if t.S == "" {
			continue
		}
		size := math.Max(t.FontSize, 1)
		switch {
		case first:
			first = false
		case math.Abs(t.Y-lastY) > 0.5*math.Max(lastSize, 1):
			lines = append(lines, b.String())
			b.Reset()
		case t.X-lastX > 0.12*size:
			if s := b.String(); s != "" && !strings.HasSuffix(s, " ") && !strings.HasPrefix(t.S, " ") {
				b.WriteByte(' ')
			}
		}
		b.WriteString(t.S)
		lastX, lastY, lastSize = t.X+t.W, t.Y, t.FontSize
	}
	if b.Len() > 0 {
		lines = append(lines, b.String())
	}
	for i, l := range lines {
		lines[i] = normalizePDFLine(l)
	}
	return lines
}

var ligatures = strings.NewReplacer(
	"ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl", "ﬃ", "ffi", "ﬄ", "ffl",
	"ﬅ", "st", "ﬆ", "st", " ", " ",
)

// normalizePDFLine expands typographic ligatures (so "deﬁnition" is found by
// a search for "definition"), repairs invalid UTF-8 from broken font
// encodings, drops control characters and trims trailing space.
func normalizePDFLine(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = ligatures.Replace(s)
	s = stripControl(s)
	return strings.TrimRight(s, " \t")
}

func classifyPDFError(name, msg string) error {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "encrypt") || strings.Contains(low, "password"):
		return errf(CodeEncrypted, "%s is encrypted; save an unprotected copy and add that", name)
	case strings.Contains(low, "not a pdf") || strings.Contains(low, "%%eof"):
		return errf(CodeMalformed, "%s is not a complete PDF (it may be truncated)", name)
	}
	return errf(CodeMalformed, "%s could not be read as a PDF; it may be damaged", name)
}

func pageList(pages []int) string {
	var parts []string
	for i := 0; i < len(pages) && i < 10; i++ {
		parts = append(parts, fmt.Sprint(pages[i]))
	}
	s := "p. " + strings.Join(parts, ", ")
	if len(pages) > 10 {
		s += fmt.Sprintf(" and %d more", len(pages)-10)
	}
	return s
}
