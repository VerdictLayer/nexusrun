package docs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/verdictlayer/nexusrun/internal/sandbox"
)

// Isolation runs PDF extraction in a child process (normally this nexus
// binary re-executed with a hidden subcommand) so a hostile file that loops,
// allocates without bound or crashes the parser takes down only the child.
type Isolation struct {
	Exe      string        // program to run
	Args     []string      // arguments that select the child entry point
	Timeout  time.Duration // wall clock for one file
	MemBytes uint64        // address-space limit applied by the child
}

// DefaultPDFTimeout is the PRD's per-file import budget.
const DefaultPDFTimeout = 120 * time.Second

// DefaultPDFMemBytes bounds the child's address space. Go reserves virtual
// memory beyond what it uses, so this is generous relative to the 50 MiB
// input limit; it exists to stop runaway decompression, not to be tight.
const DefaultPDFMemBytes = 4 << 30

// childResult is the child's only output: either units or a coded error.
type childResult struct {
	Units    []Unit   `json:"units,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Code     string   `json:"code,omitempty"`
	Message  string   `json:"message,omitempty"`
}

// childRequest travels on stdin ahead of the PDF bytes, as one JSON line.
type childRequest struct {
	Name   string `json:"name"`
	Limits Limits `json:"limits"`
}

// UseIsolation makes Parse extract PDFs through iso from now on. The CLI
// calls it once at startup; tests that never call it extract in process.
func UseIsolation(iso Isolation) {
	if iso.Timeout <= 0 {
		iso.Timeout = DefaultPDFTimeout
	}
	if iso.MemBytes == 0 {
		iso.MemBytes = DefaultPDFMemBytes
	}
	parsePDF = iso.extract
}

func init() { parsePDF = ExtractPDF }

func (iso Isolation) extract(name string, data []byte, lim Limits) ([]Unit, []string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), iso.Timeout)
	defer cancel()
	req, _ := json.Marshal(childRequest{Name: name, Limits: lim})
	cmd := exec.CommandContext(ctx, iso.Exe, iso.Args...)
	cmd.Stdin = io.MultiReader(bytes.NewReader(append(req, '\n')), bytes.NewReader(data))
	// The child inherits nothing it does not need: no environment beyond the
	// variables that select its limits, and no working directory of note.
	cmd.Env = []string{fmt.Sprintf("NEXUS_DOCS_MEM=%d", iso.MemBytes)}
	cmd.Dir = os.TempDir()
	// After a kill, stop waiting for the pipes within a second even if a
	// grandchild still holds them open; otherwise a child that forks can
	// hang the caller past its timeout.
	cmd.WaitDelay = time.Second
	ownGroup(cmd)
	// Output is bounded: extracted text is at most ExtractedBytes, and JSON
	// escaping at most sextuples it.
	maxOut := lim.ExtractedBytes*6 + 1<<20
	// Exceeding the output bound kills the child at once rather than
	// leaving it blocked on a full pipe until the timeout.
	out := limitedBuffer{max: maxOut, onOver: cancel}
	stderr := limitedBuffer{max: 64 << 10, onOver: cancel}
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if out.over {
		return nil, nil, errf(CodeLimitExceeded, "%s produced more text than allowed", name)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, nil, errf(CodeLimitExceeded, "%s took longer than %s to read; it may be damaged or too complex", name, iso.Timeout)
	}
	var res childResult
	if jerr := json.Unmarshal(out.Bytes(), &res); jerr != nil {
		// No parseable answer: the child crashed or hit its memory limit.
		if err == nil {
			err = jerr
		}
		return nil, nil, errf(CodeMalformed, "%s could not be read as a PDF; the reader stopped (%v)", name, firstLine(err.Error()))
	}
	if res.Code != "" {
		return nil, nil, &Error{Code: res.Code, Msg: res.Message}
	}
	return res.Units, res.Warnings, nil
}

// ServeChild is the child entry point: it confines itself, reads one request
// and PDF from stdin, extracts in process and writes one JSON result. It never
// touches the filesystem or network on purpose, so the confinement can deny
// both.
func ServeChild(stdin io.Reader, stdout io.Writer) error {
	confine()
	enc := json.NewEncoder(stdout)
	reply := func(units []Unit, warnings []string, err error) error {
		res := childResult{Units: units, Warnings: warnings}
		if err != nil {
			res = childResult{Code: CodeOf(err), Message: err.Error()}
			if res.Code == "" {
				res.Code = CodeMalformed
			}
		}
		return enc.Encode(res)
	}
	br := newLineReader(stdin, 64<<10)
	line, err := br.line()
	if err != nil {
		return reply(nil, nil, errf(CodeMalformed, "bad request: %v", err))
	}
	var req childRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return reply(nil, nil, errf(CodeMalformed, "bad request: %v", err))
	}
	data, err := ReadBounded(br, req.Limits.PDFBytes, req.Name)
	if err != nil {
		return reply(nil, nil, err)
	}
	return reply(ExtractPDF(req.Name, data, req.Limits))
}

// confine applies best-effort limits to the child itself: an address-space
// and CPU limit (Unix) and, on Linux with Landlock, no network and no
// filesystem access beyond system libraries. Failure to confine is not fatal:
// the parent's timeout and output bounds still apply.
func confine() {
	var mem uint64
	fmt.Sscan(os.Getenv("NEXUS_DOCS_MEM"), &mem)
	setLimits(mem, uint64(DefaultPDFTimeout/time.Second))
	if sandbox.Supported() {
		_ = sandbox.Apply(sandbox.Policy{})
	}
}

// limitedBuffer collects a child's output up to max bytes. It wraps rather
// than embeds bytes.Buffer on purpose: an embedded Buffer brings ReadFrom,
// which io.Copy (and so os/exec) prefers over Write, bypassing the bound.
type limitedBuffer struct {
	buf    bytes.Buffer
	max    int64
	over   bool
	onOver func()
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len()+len(p)) > b.max {
		if !b.over && b.onOver != nil {
			b.onOver()
		}
		b.over = true
		return 0, errors.New("output limit exceeded")
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

type lineReader struct {
	r   io.Reader
	buf []byte
	max int
}

func newLineReader(r io.Reader, max int) *lineReader { return &lineReader{r: r, max: max} }

// line reads up to the first newline, keeping any bytes after it for Read.
func (l *lineReader) line() ([]byte, error) {
	tmp := make([]byte, 4096)
	for {
		if i := bytes.IndexByte(l.buf, '\n'); i >= 0 {
			line := l.buf[:i]
			l.buf = l.buf[i+1:]
			return line, nil
		}
		if len(l.buf) > l.max {
			return nil, errors.New("request line too long")
		}
		n, err := l.r.Read(tmp)
		l.buf = append(l.buf, tmp[:n]...)
		if err != nil {
			if err == io.EOF {
				return nil, errors.New("missing request line")
			}
			return nil, err
		}
	}
}

func (l *lineReader) Read(p []byte) (int, error) {
	if len(l.buf) > 0 {
		n := copy(p, l.buf)
		l.buf = l.buf[n:]
		return n, nil
	}
	return l.r.Read(p)
}

func firstLine(s string) string {
	if i := bytes.IndexByte([]byte(s), '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}
