package docs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadSourcesWalksFoldersAndFiles(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"docs/a.md":           "# A\n\nalpha\n",
		"docs/sub/b.txt":      "bravo\n",
		"docs/.hidden.md":     "skipped\n",
		"docs/.git/config.md": "skipped\n",
		"extra/c.markdown":    "# C\n\ncharlie\n",
		"nexus.yaml":          "not read\n",
	})
	files, err := ReadSources(dir, []string{"docs/", "extra/c.markdown", "docs"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Path)
	}
	if strings.Join(got, ",") != "docs/a.md,docs/sub/b.txt,extra/c.markdown" {
		t.Fatalf("files = %v", got)
	}
	if string(files[1].Data) != "bravo\n" {
		t.Fatalf("data = %q", files[1].Data)
	}
}

func TestReadSourcesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		sources []string
		want    string
	}{
		{"missing", nil, []string{"docs"}, "docs does not exist in the unit"},
		{"other format", map[string]string{"docs/a.md": "a", "docs/b.docx": "b"}, []string{"docs"}, "docs/b.docx is not a PDF, Markdown or text file"},
		{"empty folder", map[string]string{"docs/.keep": ""}, []string{"docs"}, "hold no PDF, Markdown or text files"},
		{"same name", map[string]string{"docs/a/guide.md": "1", "docs/b/Guide.md": "2"}, []string{"docs"}, "have the same name"},
		{"escape", map[string]string{"docs/a.md": "a"}, []string{"../outside"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, tc.files)
			_, err := ReadSources(dir, tc.sources)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReadSourcesRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	writeFiles(t, filepath.Dir(outside), map[string]string{"secret.md": "secret\n"})
	writeFiles(t, dir, map[string]string{"docs/a.md": "a\n"})
	if err := os.Symlink(outside, filepath.Join(dir, "docs", "link.md")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if _, err := ReadSources(dir, []string{"docs"}); err == nil || !strings.Contains(err.Error(), "link or special file") {
		t.Fatalf("a link inside a folder: error = %v", err)
	}
	if _, err := ReadSources(dir, []string{"docs/link.md"}); err == nil {
		t.Fatal("a link named directly was read")
	}
}

func TestBuildCollectionIndexesEveryFile(t *testing.T) {
	files := []SourceFile{
		{Path: "docs/opening.md", Data: []byte("# Opening\n\nArrive 45 minutes early.\n")},
		{Path: "docs/returns.txt", Data: []byte("Refunds over 200 dollars need approval.\n")},
	}
	snap, err := BuildCollection(NewStore(t.TempDir()), "release", files)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Meta.Documents != 2 || snap.Meta.Name != "release" {
		t.Fatalf("meta = %+v", snap.Meta)
	}
	res, err := snap.Search("refunds approval", DefaultSearchOptions)
	if err != nil || len(res.Evidence) == 0 || res.Evidence[0].DocName != "returns.txt" {
		t.Fatalf("search = %+v, %v", res, err)
	}
	bad := append(files, SourceFile{Path: "docs/broken.pdf", Data: []byte("%PDF-1.4 not really")})
	s := NewStore(t.TempDir())
	if _, err := BuildCollection(s, "release", bad); err == nil || !strings.Contains(err.Error(), "docs/broken.pdf") {
		t.Fatalf("unreadable file: error = %v", err)
	}
	if cols, _ := s.List(); len(cols) != 0 {
		t.Fatalf("a failed build left %d collection(s)", len(cols))
	}
}
