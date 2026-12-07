// Package docs is NexusRun's local document engine: it turns user-selected
// files into normalized text with exact source locators, splits that text into
// deterministic chunks, and (in later files) indexes and retrieves them so an
// answer can cite the page or lines it came from.
//
// The rules, in order:
//
//   - Every input is hostile. Sizes are checked before large allocations, and
//     nothing in a document is executed, fetched or rendered.
//   - Text is never silently corrupted or truncated. Invalid UTF-8 is refused
//     with an error, and a document over a limit is refused rather than cut.
//   - Every piece of text keeps a locator back to its source: a physical PDF
//     page, or a line range and heading for text and Markdown. Citations are
//     derived from locators, never from what a model claims.
//   - Identities are content digests and opaque IDs, never user paths.
package docs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ParserVersion changes whenever parsing or normalization could produce
// different text for the same bytes, so stored collections know to reindex.
const ParserVersion = 1

// Format is a supported document format.
type Format string

const (
	FormatText     Format = "text"
	FormatMarkdown Format = "markdown"
	FormatPDF      Format = "pdf"
)

// Error codes reported to users and tools. They are stable strings so the CLI
// and Studio can map them to guidance.
const (
	CodeUnsupported   = "UNSUPPORTED_FORMAT"
	CodeTooLarge      = "TOO_LARGE"
	CodeInvalidText   = "INVALID_ENCODING"
	CodeBinary        = "BINARY_CONTENT"
	CodeEmpty         = "EMPTY_DOCUMENT"
	CodeOCRRequired   = "OCR_REQUIRED"
	CodeEncrypted     = "ENCRYPTED"
	CodeMalformed     = "MALFORMED"
	CodeLimitExceeded = "LIMIT_EXCEEDED"
)

// Error is a document problem with a stable code and a readable message.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func errf(code, format string, a ...any) error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// CodeOf returns the stable code of a document error, or "" for any other error.
func CodeOf(err error) string {
	var de *Error
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

// Limits bounds what one document may cost. Defaults come from the PRD and
// may only be configured downward by callers.
type Limits struct {
	PDFBytes       int64
	PDFPages       int
	TextBytes      int64
	ExtractedBytes int64
}

// DefaultLimits are the initial per-document bounds.
var DefaultLimits = Limits{
	PDFBytes:       50 << 20,
	PDFPages:       500,
	TextBytes:      10 << 20,
	ExtractedBytes: 10 << 20,
}

// Locator points at the exact source of a piece of text. Page is a one-based
// physical PDF page and is zero for text formats; lines are one-based and
// inclusive, and zero for PDF.
type Locator struct {
	Page      int    `json:"page,omitempty"`
	StartLine int    `json:"startLine,omitempty"`
	EndLine   int    `json:"endLine,omitempty"`
	Heading   string `json:"heading,omitempty"`
}

// String renders a locator for people: "p. 12", "lines 4–9 · Setup".
func (l Locator) String() string {
	var s string
	switch {
	case l.Page > 0:
		s = fmt.Sprintf("p. %d", l.Page)
	case l.StartLine == l.EndLine:
		s = fmt.Sprintf("line %d", l.StartLine)
	default:
		s = fmt.Sprintf("lines %d–%d", l.StartLine, l.EndLine)
	}
	if l.Heading != "" {
		s += " · " + l.Heading
	}
	return s
}

// Unit is one citation-bearing region of a document: a PDF page, a Markdown
// section, or the whole of a plain text file. Chunks never cross units, so no
// citation spans two pages.
type Unit struct {
	Locator Locator
	// Lines holds the unit's normalized text, one entry per source line, so a
	// chunk taken from it can report an exact line range. PDF pages use the
	// extractor's line breaks; their line numbers are not shown to users.
	Lines []string
	// Flags note extraction quality, e.g. "empty" for a PDF page with no text.
	Flags []string
}

// Text is the unit's normalized text.
func (u Unit) Text() string { return strings.Join(u.Lines, "\n") }

// Document is a parsed document. Name is a display basename only; it is never
// used as an identity or to reopen the file.
type Document struct {
	Name          string
	Format        Format
	Digest        string // sha256:<hex> of the original bytes
	Bytes         int64
	ParserVersion int
	Units         []Unit
	Warnings      []string
}

// DetectFormat picks a format from the file extension and the leading bytes.
// The two must agree: a ".txt" that starts with "%PDF-" is refused rather
// than guessed at.
func DetectFormat(name string, head []byte) (Format, error) {
	isPDF := bytes.HasPrefix(head, []byte("%PDF-"))
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".pdf":
		if !isPDF {
			return "", errf(CodeMalformed, "%s has a .pdf name but is not a PDF", DisplayName(name))
		}
		return FormatPDF, nil
	case ".txt", ".text", ".log":
		if isPDF {
			return "", errf(CodeMalformed, "%s is a PDF with a text file name; rename it to .pdf", DisplayName(name))
		}
		return FormatText, nil
	case ".md", ".markdown":
		if isPDF {
			return "", errf(CodeMalformed, "%s is a PDF with a Markdown file name; rename it to .pdf", DisplayName(name))
		}
		return FormatMarkdown, nil
	}
	return "", errf(CodeUnsupported, "%s: supported formats are PDF, TXT and Markdown", DisplayName(name))
}

// DisplayName reduces a name to a safe single-line basename for display. File
// names are untrusted text: control characters are dropped and length is
// bounded.
func DisplayName(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
	}
	s := b.String()
	if utf8.RuneCountInString(s) > 120 {
		s = string([]rune(s)[:120]) + "…"
	}
	if s == "" || s == "." || s == "/" {
		s = "document"
	}
	return s
}

// ReadBounded reads at most max bytes from r and fails if there is more,
// without ever holding more than max+1 bytes.
func ReadBounded(r io.Reader, max int64, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errf(CodeTooLarge, "%s is larger than the %s limit", DisplayName(name), humanBytes(max))
	}
	return data, nil
}

// Parse reads and parses one document from r. name is used for format
// detection and display only.
func Parse(name string, r io.Reader, lim Limits) (*Document, error) {
	max := lim.TextBytes
	if lim.PDFBytes > max {
		max = lim.PDFBytes
	}
	data, err := ReadBounded(r, max, name)
	if err != nil {
		return nil, err
	}
	return ParseBytes(name, data, lim)
}

// ParseBytes parses a document already held in memory.
func ParseBytes(name string, data []byte, lim Limits) (*Document, error) {
	head := data
	if len(head) > 8 {
		head = head[:8]
	}
	f, err := DetectFormat(name, head)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	doc := &Document{
		Name:          DisplayName(name),
		Format:        f,
		Digest:        "sha256:" + hex.EncodeToString(sum[:]),
		Bytes:         int64(len(data)),
		ParserVersion: ParserVersion,
	}
	switch f {
	case FormatText, FormatMarkdown:
		if int64(len(data)) > lim.TextBytes {
			return nil, errf(CodeTooLarge, "%s is larger than the %s limit for text files", doc.Name, humanBytes(lim.TextBytes))
		}
		lines, err := normalizeText(doc.Name, data)
		if err != nil {
			return nil, err
		}
		if f == FormatMarkdown {
			doc.Units = markdownUnits(lines)
		} else {
			doc.Units = []Unit{{Locator: Locator{StartLine: 1, EndLine: len(lines)}, Lines: lines}}
		}
	case FormatPDF:
		if int64(len(data)) > lim.PDFBytes {
			return nil, errf(CodeTooLarge, "%s is larger than the %s limit for PDFs", doc.Name, humanBytes(lim.PDFBytes))
		}
		if doc.Units, doc.Warnings, err = parsePDF(doc.Name, data, lim); err != nil {
			return nil, err
		}
	}
	var extracted int64
	nonEmpty := false
	for _, u := range doc.Units {
		for _, l := range u.Lines {
			extracted += int64(len(l)) + 1
			if !nonEmpty && strings.TrimSpace(l) != "" {
				nonEmpty = true
			}
		}
	}
	if extracted > lim.ExtractedBytes {
		return nil, errf(CodeLimitExceeded, "%s has more than %s of text; split it into smaller files", doc.Name, humanBytes(lim.ExtractedBytes))
	}
	if !nonEmpty {
		if f == FormatPDF {
			return nil, errf(CodeOCRRequired, "%s has no text layer (it looks scanned); PrivateDocs reads PDFs that contain text", doc.Name)
		}
		return nil, errf(CodeEmpty, "%s is empty", doc.Name)
	}
	return doc, nil
}

// parsePDF extracts a PDF's pages. It is ExtractPDF in process until
// UseIsolation switches it to a bounded child process.
var parsePDF func(name string, data []byte, lim Limits) ([]Unit, []string, error)

// normalizeText decodes UTF-8 text into lines: an optional BOM is removed,
// CRLF and lone CR become LF, and control characters other than tab are
// dropped. Binary or invalid UTF-8 input is refused, never patched.
func normalizeText(name string, data []byte) ([]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, errf(CodeBinary, "%s contains binary data, not text", name)
	}
	if !utf8.Valid(data) {
		off := 0
		for off < len(data) {
			r, size := utf8.DecodeRune(data[off:])
			if r == utf8.RuneError && size <= 1 {
				break
			}
			off += size
		}
		line := bytes.Count(data[:off], []byte("\n")) + 1
		return nil, errf(CodeInvalidText, "%s is not valid UTF-8 (first problem on line %d); save it as UTF-8 and add it again", name, line)
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimSuffix(s, "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = stripControl(l)
	}
	return lines, nil
}

func stripControl(s string) string {
	clean := true
	for _, r := range s {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// markdownUnits splits Markdown into sections at ATX headings ("# Title").
// Each section keeps its exact line range and the heading path above it, so a
// citation reads "lines 40–52 · Install › Linux". Headings inside fenced code
// blocks are not headings. Raw HTML stays as literal text.
func markdownUnits(lines []string) []Unit {
	var units []Unit
	var path []string // heading text by level-1 index
	start := 1
	inFence := false
	fence := ""
	flush := func(end int) {
		if end < start {
			return
		}
		seg := lines[start-1 : end]
		blank := true
		for _, l := range seg {
			if strings.TrimSpace(l) != "" {
				blank = false
				break
			}
		}
		if !blank {
			units = append(units, Unit{
				Locator: Locator{StartLine: start, EndLine: end, Heading: strings.Join(nonEmpty(path), " › ")},
				Lines:   seg,
			})
		}
	}
	for i, l := range lines {
		t := strings.TrimLeft(l, " ")
		if len(l)-len(t) <= 3 && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")) {
			marker := t[:3]
			if !inFence {
				inFence, fence = true, marker
			} else if marker == fence {
				inFence = false
			}
			continue
		}
		if inFence {
			continue
		}
		level, text, ok := atxHeading(l)
		if !ok {
			continue
		}
		flush(i) // lines before this heading
		start = i + 1
		if len(path) < level {
			path = append(path, make([]string, level-len(path))...)
		}
		path = path[:level]
		path[level-1] = text
	}
	flush(len(lines))
	return units
}

func atxHeading(l string) (level int, text string, ok bool) {
	t := strings.TrimLeft(l, " ")
	if len(l)-len(t) > 3 {
		return 0, "", false
	}
	for level < len(t) && level < 7 && t[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return 0, "", false
	}
	rest := t[level:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0, "", false
	}
	rest = strings.TrimSpace(rest)
	rest = strings.TrimSpace(strings.TrimRight(rest, "#"))
	if utf8.RuneCountInString(rest) > 200 {
		rest = string([]rune(rest)[:200]) + "…"
	}
	return level, rest, true
}

func nonEmpty(ss []string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
