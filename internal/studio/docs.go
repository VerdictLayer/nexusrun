package studio

// Document collections for apps that answer from documents (PrivateDocs).
//
// Every operation runs the nexus command (`nexus docs ...`) rather than
// touching the collection store in this process: the command is where PDFs
// are opened in their confined helper, collections are locked, and limits are
// enforced, so Studio adds no second path to keep in step. The page names
// collections by ID and sends file contents with a plain name; it never names
// a path on this computer.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxDocumentUpload bounds one uploaded file; the command applies its
	// own, per-format limits after this.
	maxDocumentUpload = 50 << 20
	docsTimeout       = 3 * time.Minute
	maxDocsOutput     = 4 << 20
)

var (
	collectionIDRE   = regexp.MustCompile(`^col_[0-9a-f]{16}$`)
	documentExtRE    = regexp.MustCompile(`(?i)\.(pdf|md|markdown|txt)$`)
	collectionNameRE = regexp.MustCompile(`^[^\x00-\x1f\x7f<>]{1,80}$`)
)

func (p *project) docsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/docs/collections", p.docsCollections)
	mux.HandleFunc("POST /api/docs/collections", p.docsCreate)
	mux.HandleFunc("POST /api/docs/files", p.docsAddFile)
	mux.HandleFunc("POST /api/hub/app/sample-documents", p.hubSampleDocuments)
}

// docsCommand runs `nexus docs ...` against Studio's own store and returns
// its standard output. A non-zero exit with JSON on standard output (some
// files of several failed) is returned with the output and the error both.
func (p *project) docsCommand(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, docsTimeout)
	defer cancel()
	tmp, err := os.MkdirTemp("", "studio-docs-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	cmd := p.command(ctx, tmp, append([]string{"docs"}, args...)...)
	cmd.Env = append(os.Environ(), "NEXUSRUN_HOME="+p.hub.home)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout limitedBuffer
	stdout.limit = maxDocsOutput
	stderr := &tailWriter{}
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	runErr := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, errors.New("this took too long and was stopped")
	}
	if runErr != nil {
		msg := stderr.tail()
		if msg == "" {
			msg = runErr.Error()
		}
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return stdout.buf, errors.New(msg)
		}
		return nil, errors.New(msg)
	}
	return stdout.buf, nil
}

type collectionView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Documents int    `json:"documents"`
	Chunks    int    `json:"chunks"`
	Updated   string `json:"updated"`
}

func (p *project) listCollections(ctx context.Context) ([]collectionView, error) {
	out, err := p.docsCommand(ctx, nil, "list", "--json")
	if err != nil {
		return nil, err
	}
	cols := []collectionView{}
	if err := json.Unmarshal(out, &cols); err != nil {
		return nil, errors.New("the collection list could not be read")
	}
	if cols == nil {
		cols = []collectionView{}
	}
	return cols, nil
}

func (p *project) docsCollections(w http.ResponseWriter, r *http.Request) {
	cols, err := p.listCollections(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": cols})
}

func (p *project) createCollection(ctx context.Context, name string) (*collectionView, error) {
	out, err := p.docsCommand(ctx, nil, "create", name, "--json")
	if err != nil {
		return nil, err
	}
	var c collectionView
	if err := json.Unmarshal(out, &c); err != nil || !collectionIDRE.MatchString(c.ID) {
		return nil, errors.New("the new collection could not be read")
	}
	return &c, nil
}

func (p *project) docsCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !collectionNameRE.MatchString(in.Name) || strings.HasPrefix(in.Name, "-") {
		fail(w, http.StatusBadRequest, "a collection name is 1-80 characters of plain text")
		return
	}
	c, err := p.createCollection(r.Context(), in.Name)
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

type fileResult struct {
	File     string   `json:"file"`
	Status   string   `json:"status"`
	Document string   `json:"document,omitempty"`
	Pages    int      `json:"pages,omitempty"`
	Lines    int      `json:"lines,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// addFiles runs `nexus docs add` on files already on disk and returns its
// per-file results. Some files failing is a result, not an error.
func (p *project) addFiles(ctx context.Context, col string, paths []string) ([]fileResult, error) {
	out, err := p.docsCommand(ctx, nil, append([]string{"add", col, "--json", "--"}, paths...)...)
	var res []fileResult
	if jerr := json.Unmarshal(out, &res); jerr != nil || len(res) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("the result could not be read")
	}
	return res, nil
}

func (p *project) docsAddFile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Collection string `json:"collection"`
		FileName   string `json:"fileName"`
		Data       []byte `json:"data"` // base64 in JSON
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDocumentUpload*4/3+maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "invalid request: %v", err)
		return
	}
	if !collectionIDRE.MatchString(in.Collection) {
		fail(w, http.StatusBadRequest, "not a collection ID")
		return
	}
	name := documentName(in.FileName)
	if !documentExtRE.MatchString(name) {
		fail(w, http.StatusBadRequest, "PrivateDocs reads PDF, Markdown and text files (.pdf, .md, .markdown, .txt)")
		return
	}
	if len(in.Data) == 0 || len(in.Data) > maxDocumentUpload {
		fail(w, http.StatusBadRequest, "a file must be 1 byte to %d MB", maxDocumentUpload>>20)
		return
	}
	// The command reads the file from a private folder that is removed as
	// soon as it returns; only the extracted text is kept in the collection.
	tmp, err := os.MkdirTemp("", "studio-upload-*")
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer os.RemoveAll(tmp)
	f := filepath.Join(tmp, name)
	if err := os.WriteFile(f, in.Data, 0o600); err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	res, err := p.addFiles(r.Context(), in.Collection, []string{f})
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, res[0])
}

// documentName is the uploaded file's plain base name, at most 120 bytes, used as the
// document's name in the collection and in citations.
func documentName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == ':' {
			return -1
		}
		return r
	}, n)
	n = strings.TrimLeft(strings.TrimSpace(n), ".-")
	for len(n) > 120 {
		_, size := utf8.DecodeLastRuneInString(n[:len(n)-len(filepath.Ext(n))])
		n = n[:len(n)-len(filepath.Ext(n))-size] + filepath.Ext(n)
	}
	return n
}

// hubSampleDocuments puts an installed app's sample documents in a
// collection, so the app can be tried before adding one's own files. A
// collection made from them earlier, under the same name, is reused.
func (p *project) hubSampleDocuments(w http.ResponseWriter, r *http.Request) {
	var in struct {
		App string `json:"app"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	rec, d, v, err := p.hub.openApp(r.Context(), in.App)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	if !v.Ready {
		fail(w, http.StatusConflict, "%s", v.Problem)
		return
	}
	if d == nil {
		fail(w, http.StatusNotFound, "this app has no sample documents")
		return
	}
	files, err := d.SampleDocumentFiles(rec.Dir)
	if err != nil {
		fail(w, http.StatusNotFound, "%v", err)
		return
	}
	name := d.Title + " samples"
	cols, err := p.listCollections(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	for _, c := range cols {
		if c.Name == name && c.Documents > 0 {
			writeJSON(w, http.StatusOK, c)
			return
		}
	}
	c, err := p.createCollection(r.Context(), name)
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(rec.Dir, filepath.FromSlash(f))
	}
	res, err := p.addFiles(r.Context(), c.ID, paths)
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "%v", err)
		return
	}
	for _, f := range res {
		if f.Status == "added" {
			c.Documents++
		}
	}
	writeJSON(w, http.StatusOK, c)
}

// askCollection answers a question from a collection with an installed
// documents app, through `nexus docs ask`, and returns the cited answer.
func (p *project) askCollection(ctx context.Context, appDir, col, question string) (map[string]any, error) {
	out, err := p.docsCommand(ctx, []byte(question), "ask", col, "-", "--app", appDir, "--json")
	if err != nil {
		return nil, err
	}
	var ans map[string]any
	if err := json.Unmarshal(out, &ans); err != nil {
		return nil, errors.New("the app ran but its answer could not be read")
	}
	return ans, nil
}
