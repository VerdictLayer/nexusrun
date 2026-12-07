package docs

import (
	"bytes"
	"strings"
	"testing"
)

func TestDetectFormat(t *testing.T) {
	cases := []struct {
		name string
		head string
		want Format
		code string
	}{
		{"guide.pdf", "%PDF-1.7", FormatPDF, ""},
		{"GUIDE.PDF", "%PDF-1.4", FormatPDF, ""},
		{"notes.txt", "hello", FormatText, ""},
		{"README.md", "# Hi", FormatMarkdown, ""},
		{"fake.pdf", "hello", "", CodeMalformed},
		{"sneaky.txt", "%PDF-1.7", "", CodeMalformed},
		{"book.docx", "PK\x03\x04", "", CodeUnsupported},
		{"noext", "hello", "", CodeUnsupported},
	}
	for _, c := range cases {
		got, err := DetectFormat(c.name, []byte(c.head))
		if CodeOf(err) != c.code || got != c.want {
			t.Errorf("%s: got %q, %v; want %q, code %q", c.name, got, err, c.want, c.code)
		}
	}
}

func TestDisplayNameIsSafe(t *testing.T) {
	cases := map[string]string{
		"/home/me/secret/plan.txt":       "plan.txt",
		`C:\Users\me\plan.txt`:           "plan.txt",
		"evil\x1b[31mred\nname.md":       "evil[31mredname.md",
		"":                               "document",
		strings.Repeat("a", 300) + ".md": strings.Repeat("a", 120) + "…",
	}
	for in, want := range cases {
		if got := DisplayName(in); got != want {
			t.Errorf("DisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTextNormalization(t *testing.T) {
	doc, err := ParseBytes("a.txt", []byte("\xef\xbb\xbfone\r\ntwo\rthree\x07\n"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Units) != 1 {
		t.Fatalf("units = %d", len(doc.Units))
	}
	u := doc.Units[0]
	if got := u.Text(); got != "one\ntwo\nthree" {
		t.Errorf("text = %q", got)
	}
	if u.Locator.StartLine != 1 || u.Locator.EndLine != 3 {
		t.Errorf("locator = %+v", u.Locator)
	}
	if !strings.HasPrefix(doc.Digest, "sha256:") || doc.ParserVersion != ParserVersion {
		t.Errorf("identity = %q v%d", doc.Digest, doc.ParserVersion)
	}
}

func TestTextRefusals(t *testing.T) {
	cases := []struct {
		name, data, code string
	}{
		{"bad.txt", "ok line\nbad \xff byte\n", CodeInvalidText},
		{"bin.txt", "abc\x00def", CodeBinary},
		{"empty.txt", "", CodeEmpty},
		{"blank.md", "\n  \n\t\n", CodeEmpty},
	}
	for _, c := range cases {
		_, err := ParseBytes(c.name, []byte(c.data), DefaultLimits)
		if CodeOf(err) != c.code {
			t.Errorf("%s: err = %v, want code %s", c.name, err, c.code)
		}
	}
	_, err := ParseBytes("bad.txt", []byte("ok\nok\nbad \xff\n"), DefaultLimits)
	if err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("invalid UTF-8 error should name the line: %v", err)
	}
}

func TestLimitsAreEnforcedNotTruncated(t *testing.T) {
	lim := DefaultLimits
	lim.TextBytes = 100
	_, err := ParseBytes("big.txt", bytes.Repeat([]byte("x"), 101), lim)
	if CodeOf(err) != CodeTooLarge {
		t.Fatalf("err = %v", err)
	}
	// Parse must not read past the limit to discover the size.
	r := &countingReader{n: 1 << 30}
	_, err = Parse("huge.txt", r, Limits{TextBytes: 1000, PDFBytes: 1000, ExtractedBytes: 1000})
	if CodeOf(err) != CodeTooLarge {
		t.Fatalf("err = %v", err)
	}
	if r.read > 1001 {
		t.Errorf("read %d bytes for a 1000-byte limit", r.read)
	}
	lim = DefaultLimits
	lim.ExtractedBytes = 10
	_, err = ParseBytes("a.md", []byte("# A\nmore than ten bytes"), lim)
	if CodeOf(err) != CodeLimitExceeded {
		t.Errorf("extracted limit: err = %v", err)
	}
}

type countingReader struct{ n, read int }

func (c *countingReader) Read(p []byte) (int, error) {
	if len(p) > c.n-c.read {
		p = p[:c.n-c.read]
	}
	for i := range p {
		p[i] = 'a'
	}
	c.read += len(p)
	return len(p), nil
}

func TestMarkdownSections(t *testing.T) {
	src := strings.Join([]string{
		"Intro line", // 1
		"",           // 2
		"# Install",  // 3
		"Run it.",    // 4
		"## Linux",   // 5
		"apt get",    // 6
		"```",        // 7
		"# not a heading",
		"```",           // 9
		"#hashtag text", // 10 not a heading (no space)
		"## macOS ##",   // 11
		"brew",          // 12
		"# Use",         // 13
		"<script>alert(1)</script>",
	}, "\n")
	doc, err := ParseBytes("g.md", []byte(src), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	want := []Locator{
		{StartLine: 1, EndLine: 2},
		{StartLine: 3, EndLine: 4, Heading: "Install"},
		{StartLine: 5, EndLine: 10, Heading: "Install › Linux"},
		{StartLine: 11, EndLine: 12, Heading: "Install › macOS"},
		{StartLine: 13, EndLine: 14, Heading: "Use"},
	}
	if len(doc.Units) != len(want) {
		t.Fatalf("units = %d: %+v", len(doc.Units), doc.Units)
	}
	for i, w := range want {
		if doc.Units[i].Locator != w {
			t.Errorf("unit %d locator = %+v, want %+v", i, doc.Units[i].Locator, w)
		}
	}
	if !strings.Contains(doc.Units[4].Text(), "<script>alert(1)</script>") {
		t.Error("raw HTML must stay literal text")
	}
}

func TestBrokenPDFIsMalformed(t *testing.T) {
	_, err := ParseBytes("a.pdf", []byte("%PDF-1.7\n..."), DefaultLimits)
	if CodeOf(err) != CodeMalformed {
		t.Errorf("err = %v", err)
	}
}

func TestLocatorString(t *testing.T) {
	cases := map[Locator]string{
		{Page: 12}:                 "p. 12",
		{StartLine: 4, EndLine: 4}: "line 4",
		{StartLine: 4, EndLine: 9, Heading: "Setup"}: "lines 4–9 · Setup",
	}
	for l, want := range cases {
		if got := l.String(); got != want {
			t.Errorf("%+v = %q, want %q", l, got, want)
		}
	}
}
