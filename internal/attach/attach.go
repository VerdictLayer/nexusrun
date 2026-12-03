// Package attach turns a local text file — usually a log — into a bounded,
// clearly delimited block of a prompt.
//
// The same formatting is used by `nexus run --input` and by eval cases that
// name an input file, so an acceptance suite measures exactly what a user's
// run sends to the model.
//
// The rules, in order:
//
//   - Binary content is refused rather than fed to the model as noise.
//   - Invalid UTF-8 is replaced and reported, never silently dropped.
//   - Obvious credentials (password=…, bearer tokens, cloud and forge keys,
//     private key blocks) are redacted before anything else happens, so the
//     model never sees a value it could repeat.
//   - When the text does not fit, whole lines are kept from the end, where
//     the most recent events are, and the block says which lines were left
//     out. Truncation is never silent.
//   - Every line is numbered with its position in the original file, so
//     evidence can be cited and checked.
package attach

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxBytes is how much formatted text an input may contribute:
	// about 130 typical log lines, roughly 2,500 tokens. Measured with the
	// Log Inspector suite, a 1.5B model kept to its answer format at 8 KiB
	// and lost it at 16 KiB; a smaller prompt is also much faster to process
	// on a CPU. Larger models can be given more with --input-max-bytes.
	DefaultMaxBytes = 8 << 10

	// MaxReadBytes bounds what is read at all. Anything larger should be cut
	// down first (for example with tail) rather than loaded into memory.
	MaxReadBytes = 64 << 20
)

// ErrBinary is returned for content that is not text.
var ErrBinary = errors.New("input looks like a binary file, not text")

// ErrEmpty is returned for input with no visible text. Attaching an empty
// file is almost always a mistake (the wrong path, a log not yet written),
// and a model asked about nothing tends to invent something.
var ErrEmpty = errors.New("input is empty; there is nothing to send")

// Options control formatting.
type Options struct {
	// MaxBytes caps the formatted lines; 0 means DefaultMaxBytes.
	MaxBytes int
}

// Result is a formatted input and what was done to it.
type Result struct {
	Name        string
	Text        string // the numbered lines that were kept
	TotalLines  int
	FirstLine   int // 1-based number of the first kept line; 0 when empty
	LastLine    int
	Truncated   bool
	Redactions  int
	InvalidUTF8 bool

	lines []string // the redacted original lines, all of them, 0-indexed
}

// Read reads at most MaxReadBytes from r, failing if there is more.
func Read(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxReadBytes {
		return nil, fmt.Errorf("input is larger than %d MiB; pass a shorter excerpt, for example the output of tail -n 2000", MaxReadBytes>>20)
	}
	return data, nil
}

// Format prepares data for a prompt.
func Format(name string, data []byte, o Options) (Result, error) {
	max := o.MaxBytes
	if max <= 0 {
		max = DefaultMaxBytes
	}
	res := Result{Name: name}
	if looksBinary(data) {
		return res, ErrBinary
	}
	if !utf8.Valid(data) {
		res.InvalidUTF8 = true
		data = bytes.ToValidUTF8(data, []byte("\uFFFD"))
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text, res.Redactions = Redact(text)
	text = strings.TrimRight(text, "\n")
	if strings.TrimSpace(text) == "" {
		return res, ErrEmpty
	}
	lines := strings.Split(text, "\n")
	res.TotalLines = len(lines)

	// Keep whole lines from the end until the budget is spent.
	numbered := make([]string, 0, len(lines))
	used := 0
	first := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		l := strconv.Itoa(i+1) + ": " + escapeDelimiter(lines[i])
		if used+len(l)+1 > max {
			break
		}
		used += len(l) + 1
		numbered = append(numbered, l)
		first = i
	}
	if len(numbered) == 0 {
		// A single line longer than the whole budget: keep its end.
		l := lines[len(lines)-1]
		keep := max - 32
		if keep < 1 {
			keep = 1
		}
		if len(l) > keep {
			l = l[len(l)-keep:]
			for !utf8.ValidString(l) && len(l) > 0 {
				l = l[1:]
			}
		}
		numbered = append(numbered, strconv.Itoa(len(lines))+": …"+escapeDelimiter(l))
		first = len(lines) - 1
		res.Truncated = true
	}
	for i, j := 0, len(numbered)-1; i < j; i, j = i+1, j-1 {
		numbered[i], numbered[j] = numbered[j], numbered[i]
	}
	res.FirstLine, res.LastLine = first+1, len(lines)
	if first > 0 {
		res.Truncated = true
	}
	res.Text = strings.Join(numbered, "\n")
	res.lines = lines
	return res, nil
}

// Notes describes, in plain words, what formatting did. It is shown to the
// user on stderr and is also part of the prompt, so the model can say that
// it only saw part of the file.
func (r Result) Notes() []string {
	var n []string
	if r.Truncated {
		n = append(n, fmt.Sprintf("only lines %d-%d of %d fit; earlier lines were left out", r.FirstLine, r.LastLine, r.TotalLines))
	}
	if r.InvalidUTF8 {
		n = append(n, "bytes that were not valid UTF-8 were replaced with \uFFFD")
	}
	if r.Redactions > 0 {
		n = append(n, fmt.Sprintf("%d credential-like value(s) were replaced with [REDACTED]", r.Redactions))
	}
	return n
}

// Compose combines a prompt with the formatted input. The input comes
// first and the request after it: small models follow an instruction that
// sits next to the end of a long context far more reliably than one
// thousands of tokens earlier. The block is delimited, and the delimiter
// cannot be forged from inside the file, so text in the input stays data
// even when it is phrased as an instruction.
func Compose(prompt string, r Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<input name=%q total_lines=\"%d\">\n", r.Name, r.TotalLines)
	for _, n := range r.Notes() {
		b.WriteString("[note: " + n + "]\n")
	}
	if r.Text != "" {
		b.WriteString(r.Text)
		b.WriteString("\n")
	}
	b.WriteString("</input>")
	if p := strings.TrimSpace(prompt); p != "" {
		b.WriteString("\n\n")
		b.WriteString(p)
	}
	return b.String()
}

func escapeDelimiter(s string) string {
	if !strings.Contains(strings.ToLower(s), "input") {
		return s
	}
	return delimRE.ReplaceAllStringFunc(s, func(m string) string { return "<\u200b" + m[1:] })
}

var delimRE = regexp.MustCompile(`(?i)</?input\b`)

// looksBinary reports NUL bytes, or a high share of control characters, in
// the first 8 KiB.
func looksBinary(data []byte) bool {
	head := data
	if len(head) > 8192 {
		head = head[:8192]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	ctl := 0
	for _, c := range head {
		if c < 0x20 && c != '\n' && c != '\r' && c != '\t' && c != '\f' && c != 0x1b {
			ctl++
		}
	}
	return len(head) > 0 && ctl*10 > len(head)
}

type redaction struct {
	re   *regexp.Regexp
	repl string
}

// The patterns are deliberately narrow: a false positive hides evidence,
// so only shapes that are almost always credentials are matched.
var redactions = []redaction{
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`), "[REDACTED PRIVATE KEY]"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "$1 [REDACTED]"},
	{regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|client[_-]?secret))(["']?\s*[:=]\s*["']?)([^\s"',;&]+)`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:)[^\s@/]+@`), "$1[REDACTED]@"},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})\b`), "[REDACTED]"},
	{regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`), "[REDACTED]"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`), "[REDACTED]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), "[REDACTED]"},
}

// Redact replaces credential-like values and reports how many it replaced.
func Redact(s string) (string, int) {
	total := 0
	for _, r := range redactions {
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			out := r.re.ReplaceAllString(m, r.repl)
			if out != m && !strings.HasSuffix(m, "[REDACTED]") {
				total++
			}
			return out
		})
	}
	return s, total
}
