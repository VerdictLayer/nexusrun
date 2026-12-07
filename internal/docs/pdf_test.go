package docs

import (
	"flag"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ledongthuc/pdf"
	"github.com/verdictlayer/nexusrun/internal/sandbox"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPDFPagesAndText(t *testing.T) {
	doc, err := ParseBytes("manual.pdf", readFixture(t, "manual.pdf"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Format != FormatPDF || len(doc.Units) != 3 {
		t.Fatalf("format %s, %d units", doc.Format, len(doc.Units))
	}
	for i, u := range doc.Units {
		if u.Locator.Page != i+1 {
			t.Errorf("unit %d page = %d", i, u.Locator.Page)
		}
	}
	if got := doc.Units[0].Text(); !strings.Contains(got, "Inspect the seal every 30 days.") {
		t.Errorf("page 1 = %q", got)
	}
	if got := doc.Units[2].Text(); !strings.Contains(got, "E4007") || !strings.Contains(got, "Café ½ “quoted”.") {
		t.Errorf("page 3 = %q", got)
	}
	if len(doc.Units[1].Flags) != 1 || doc.Units[1].Flags[0] != "empty" {
		t.Errorf("blank page flags = %v", doc.Units[1].Flags)
	}
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "1 of 3 pages") || !strings.Contains(doc.Warnings[0], "p. 2") {
		t.Errorf("warnings = %v", doc.Warnings)
	}
	// Chunks never cross pages and carry the physical page number.
	for _, ch := range ChunkDocument(doc, DefaultChunkOptions) {
		if ch.Locator.Page == 0 || ch.Locator.StartLine != 0 {
			t.Errorf("PDF chunk locator = %+v", ch.Locator)
		}
		if strings.Contains(ch.Text, "30 days") && strings.Contains(ch.Text, "E4007") {
			t.Error("chunk crosses a page boundary")
		}
	}
}

func TestPDFRefusals(t *testing.T) {
	cases := map[string]string{
		"scanned.pdf":   CodeOCRRequired,
		"encrypted.pdf": CodeEncrypted,
		"truncated.pdf": CodeMalformed,
	}
	for name, code := range cases {
		_, err := ParseBytes(name, readFixture(t, name), DefaultLimits)
		if CodeOf(err) != code {
			t.Errorf("%s: err = %v, want %s", name, err, code)
		}
	}
	lim := DefaultLimits
	lim.PDFPages = 2
	if _, err := ParseBytes("manual.pdf", readFixture(t, "manual.pdf"), lim); CodeOf(err) != CodeTooLarge {
		t.Errorf("page limit: err = %v", err)
	}
}

func TestLayoutRebuildsSpacesAndLines(t *testing.T) {
	// Words placed by position with no space glyphs, as pdfTeX writes them.
	texts := []pdf.Text{
		{S: "Shared", X: 72, Y: 700, W: 30, FontSize: 10},
		{S: "MIME", X: 105, Y: 700, W: 25, FontSize: 10},
		{S: "de", X: 133, Y: 700, W: 10, FontSize: 10},
		{S: "ﬁned", X: 143, Y: 700, W: 20, FontSize: 10}, // kerned, no gap
		{S: "Next", X: 72, Y: 688, W: 20, FontSize: 10},
	}
	got := layoutPage(texts)
	want := []string{"Shared MIME defined", "Next"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("layout = %q, want %q", got, want)
	}
}

// TestPDFFuzzNeverPanics mutates fixtures at random. The library panics on
// many of these; ExtractPDF must turn every one into a coded error.
func TestPDFFuzzNeverPanics(t *testing.T) {
	src := readFixture(t, "manual.pdf")
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 300; i++ {
		b := append([]byte(nil), src...)
		for k := 0; k < 1+r.Intn(20); k++ {
			b[r.Intn(len(b))] = byte(r.Intn(256))
		}
		_, _, err := ExtractPDF("f.pdf", b, DefaultLimits)
		if err != nil && CodeOf(err) == "" {
			t.Fatalf("mutation %d: uncoded error %v", i, err)
		}
	}
}

var childFlag = flag.Bool("docs-child", false, "run as the PDF extraction child")

// TestHelperChild is the child entry point when this test binary is
// re-executed by the isolation tests.
func TestHelperChild(t *testing.T) {
	if !*childFlag {
		t.Skip("helper process")
	}
	if err := ServeChild(os.Stdin, os.Stdout); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func childIsolation(t *testing.T) Isolation {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Isolation{Exe: exe, Args: []string{"-test.run=^TestHelperChild$", "-docs-child"}, Timeout: 30 * time.Second, MemBytes: DefaultPDFMemBytes}
}

func TestIsolatedExtraction(t *testing.T) {
	iso := childIsolation(t)
	units, warnings, err := iso.extract("manual.pdf", readFixture(t, "manual.pdf"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 3 || !strings.Contains(units[2].Text(), "E4007") || len(warnings) != 1 {
		t.Errorf("units = %d, warnings = %v", len(units), warnings)
	}
	_, _, err = iso.extract("encrypted.pdf", readFixture(t, "encrypted.pdf"), DefaultLimits)
	if CodeOf(err) != CodeEncrypted {
		t.Errorf("encrypted through child: %v", err)
	}
}

func TestIsolationStopsHangsAndCrashes(t *testing.T) {
	// The child gets no PATH, so the shell commands use absolute paths.
	tools := map[string]string{}
	for _, name := range []string{"sh", "sleep", "cat", "yes"} {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("needs %s", name)
		}
		tools[name] = p
	}
	sh := func(script string) []string {
		for name, p := range tools {
			script = strings.ReplaceAll(script, "{"+name+"}", p)
		}
		return []string{"-c", script}
	}
	hang := Isolation{Exe: tools["sh"], Args: sh("{sleep} 10 & {sleep} 10"), Timeout: 200 * time.Millisecond}
	start := time.Now()
	_, _, err := hang.extract("slow.pdf", []byte("%PDF-"), DefaultLimits)
	if CodeOf(err) != CodeLimitExceeded || time.Since(start) > 5*time.Second {
		t.Errorf("hang: err = %v after %s", err, time.Since(start))
	}
	crash := Isolation{Exe: tools["sh"], Args: sh("{cat} >/dev/null; exit 2"), Timeout: 5 * time.Second}
	if _, _, err := crash.extract("bad.pdf", []byte("%PDF-"), DefaultLimits); CodeOf(err) != CodeMalformed {
		t.Errorf("crash: err = %v", err)
	}
	flood := Isolation{Exe: tools["sh"], Args: sh("{cat} >/dev/null; exec {yes}"), Timeout: 5 * time.Second}
	lim := DefaultLimits
	lim.ExtractedBytes = 1000
	// The output bound must stop the child at once, not wait for the timeout
	// (an embedded bytes.Buffer once let io.Copy bypass the bound entirely).
	start = time.Now()
	_, _, err = flood.extract("big.pdf", []byte("%PDF-"), lim)
	if CodeOf(err) != CodeLimitExceeded || !strings.Contains(err.Error(), "more text") || time.Since(start) > 3*time.Second {
		t.Errorf("flood: err = %v after %s", err, time.Since(start))
	}
}

var probeFlag = flag.String("docs-probe", "", "confine, then try to read this file and open a socket")

// TestHelperProbe reports what a confined child can still reach.
func TestHelperProbe(t *testing.T) {
	if *probeFlag == "" {
		t.Skip("helper process")
	}
	confine()
	if _, err := os.ReadFile(*probeFlag); err == nil {
		os.Stdout.WriteString("read-ok\n")
	} else {
		os.Stdout.WriteString("read-denied\n")
	}
	if c, err := net.Dial("tcp", "127.0.0.1:9"); err == nil || !strings.Contains(err.Error(), "refused") {
		if c != nil {
			c.Close()
		}
		os.Stdout.WriteString("net-denied\n")
	} else {
		os.Stdout.WriteString("net-ok\n")
	}
	os.Exit(0)
}

func TestChildIsConfined(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("Landlock unavailable: the child relies on rlimits, the timeout and output bounds")
	}
	exe, _ := os.Executable()
	target, _ := filepath.Abs("testdata/manual.pdf")
	out, err := exec.Command(exe, "-test.run=^TestHelperProbe$", "-docs-probe="+target).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "read-denied\nnet-denied\n" {
		t.Errorf("confined child reached: %q", got)
	}
}
