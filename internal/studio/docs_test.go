package studio

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocs stands in for `nexus docs`: it records its arguments, standard
// input and NEXUSRUN_HOME, and answers like the real command.
const fakeDocs = `
echo "$@" >> "$ARGS_FILE"
echo "home=$NEXUSRUN_HOME" >> "$ARGS_FILE"
case "$2" in
list) echo '[{"id":"col_0123456789abcdef","name":"Manuals","documents":2,"chunks":9,"updated":"2026-12-07T00:00:00Z"}]' ;;
create) echo '{"id":"col_fedcba9876543210","name":"New","documents":0,"chunks":0}' ;;
add)
  f="$6"; test -f "$f" || { echo "missing file" >&2; exit 1; }
  case "$f" in *bad.txt) echo '[{"file":"bad.txt","status":"failed","error":"empty"}]'; echo "1 of 1 files could not be added" >&2; exit 1 ;; esac
  echo "[{\"file\":\"$(basename "$f")\",\"status\":\"added\",\"document\":\"doc_1\",\"lines\":3}]" ;;
esac
`

func newDocsEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newHubEnv(t)
	e.p.exe = fakeExe(t, fakeDocs)
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("ARGS_FILE", args)
	return e, args
}

func TestDocsCollections(t *testing.T) {
	e, args := newDocsEnv(t)
	code, body := e.do("GET", "/api/docs/collections", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"id":"col_0123456789abcdef"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	code, body = e.do("POST", "/api/docs/collections", map[string]string{"name": "New"})
	if code != http.StatusOK || !strings.Contains(string(body), "col_fedcba9876543210") {
		t.Fatalf("create: %d %s", code, body)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "docs list --json") || !strings.Contains(string(got), "docs create New --json") || !strings.Contains(string(got), "home="+e.p.hub.home) {
		t.Errorf("commands:\n%s", got)
	}
	for _, name := range []string{"", "-rf", strings.Repeat("x", 81), "a\nb", "<b>"} {
		if code, _ := e.do("POST", "/api/docs/collections", map[string]string{"name": name}); code != http.StatusBadRequest {
			t.Errorf("name %q: %d", name, code)
		}
	}
}

func TestDocsAddFile(t *testing.T) {
	e, args := newDocsEnv(t)
	code, body := e.do("POST", "/api/docs/files", map[string]any{"collection": "col_0123456789abcdef", "fileName": `C:\Users\me\Notes.md`, "data": []byte("# Notes\n\nhello\n")})
	if code != http.StatusOK || !strings.Contains(string(body), `"status":"added"`) || !strings.Contains(string(body), `"file":"Notes.md"`) {
		t.Fatalf("add: %d %s", code, body)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "docs add col_0123456789abcdef --json -- ") {
		t.Errorf("command: %s", got)
	}
	// A file the command refuses is a result, not a failed request.
	code, body = e.do("POST", "/api/docs/files", map[string]any{"collection": "col_0123456789abcdef", "fileName": "bad.txt", "data": []byte("x")})
	if code != http.StatusOK || !strings.Contains(string(body), `"status":"failed"`) {
		t.Fatalf("failed file: %d %s", code, body)
	}
	for name, req := range map[string]map[string]any{
		"bad collection": {"collection": "../../etc", "fileName": "a.md", "data": []byte("x")},
		"bad kind":       {"collection": "col_0123456789abcdef", "fileName": "a.exe", "data": []byte("x")},
		"empty":          {"collection": "col_0123456789abcdef", "fileName": "a.md", "data": []byte{}},
		"path field":     {"collection": "col_0123456789abcdef", "fileName": "a.md", "path": "/etc/passwd"},
	} {
		if code, _ := e.do("POST", "/api/docs/files", req); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
}

func TestDocumentName(t *testing.T) {
	for in, want := range map[string]string{
		"report.pdf":                      "report.pdf",
		"/home/me/../x/a.md":              "a.md",
		`C:\docs\b.txt`:                   "b.txt",
		"..hidden.md":                     "hidden.md",
		"a\x00b.md":                       "ab.md",
		strings.Repeat("é", 200) + ".pdf": strings.Repeat("é", 58) + ".pdf",
	} {
		if got := documentName(in); got != want {
			t.Errorf("documentName(%q) = %q, want %q", in, got, want)
		}
	}
}
