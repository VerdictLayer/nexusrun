package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const inputSuite = `apiVersion: nexusrun.dev/v1
kind: EvalSuite
name: inputs
cases:
  - name: reads-file
    prompt: Summarize.
    input: fixtures/app.log
    expect:
      contains: ["x"]
`

func TestLoadAttachesInputFiles(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "fixtures"), 0o755)
	os.WriteFile(filepath.Join(dir, "fixtures", "app.log"), []byte("ok\npassword=hunter22\nERROR disk full\n"), 0o644)
	p := filepath.Join(dir, "suite.yaml")
	os.WriteFile(p, []byte(inputSuite), 0o644)
	s, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	got := s.Cases[0].Prompt
	for _, want := range []string{"Summarize.", `<input name="app.log"`, "3: ERROR disk full", "[REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "hunter22") {
		t.Error("credential reached the prompt")
	}
}

func TestInputMayNotEscapeTheSuite(t *testing.T) {
	for _, in := range []string{"../secret.txt", "/etc/passwd", "a/../../b", "./x"} {
		suite := strings.Replace(inputSuite, "fixtures/app.log", in, 1)
		if _, err := Parse([]byte(suite)); err == nil {
			t.Errorf("input %q accepted", in)
		}
	}
	// A symlink inside the suite directory that points outside is refused
	// when the file is opened.
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(outside, []byte("secret"), 0o644)
	os.MkdirAll(filepath.Join(dir, "fixtures"), 0o755)
	if err := os.Symlink(outside, filepath.Join(dir, "fixtures", "app.log")); err != nil {
		t.Skip(err)
	}
	p := filepath.Join(dir, "suite.yaml")
	os.WriteFile(p, []byte(inputSuite), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatal("symlink escape accepted")
	}
}

func TestRunRefusesUnloadedInputs(t *testing.T) {
	s, err := Parse([]byte(inputSuite))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), Options{Suite: s}); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Fatalf("err = %v", err)
	}
}

func TestCitesInputAssertion(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "fixtures"), 0o755)
	os.WriteFile(filepath.Join(dir, "fixtures", "app.log"), []byte("ok start\nERROR disk full on /data\nok end\n"), 0o644)
	p := filepath.Join(dir, "suite.yaml")
	os.WriteFile(p, []byte(strings.Replace(inputSuite, `contains: ["x"]`, "cites_input: true", 1)), 0o644)
	s, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	cs := s.Cases[0]
	for out, want := range map[string]bool{
		"- line 2: ERROR disk full on /data": true,
		"- line 3: ERROR disk full on /data": false,
		"The disk is full.":                  false,
	} {
		if got := citationCheck(cs, out).Pass; got != want {
			t.Errorf("%q: pass=%v, want %v", out, got, want)
		}
	}
	bad := strings.Replace(inputSuite, "    input: fixtures/app.log\n", "", 1)
	bad = strings.Replace(bad, `contains: ["x"]`, "cites_input: true", 1)
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("cites_input without input accepted")
	}
}

const documentsSuite = `apiVersion: nexusrun.dev/v1
kind: EvalSuite
name: docs
documents:
  - docs/a.md
cases:
  - name: asks
    prompt: What is the code?
    expect:
      contains: ["x"]
`

func TestSuiteDocuments(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "docs"), 0o755)
	os.WriteFile(filepath.Join(dir, "docs", "a.md"), []byte("# A\nThe code is 42.\n"), 0o644)
	p := filepath.Join(dir, "suite.yaml")
	os.WriteFile(p, []byte(documentsSuite), 0o644)
	s, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.DocumentFiles(); len(got) != 1 || got[0].Path != "docs/a.md" || !strings.Contains(string(got[0].Data), "42") {
		t.Fatalf("documents = %+v", got)
	}
	// Documents are part of what was tested: ResolveInputs reports them so
	// the suite digest covers them. A second call does not read them again.
	s2, _ := Parse([]byte(documentsSuite))
	files, err := s2.ResolveInputs(dir)
	if err != nil || len(files) != 1 || files[0].Path != "docs/a.md" {
		t.Errorf("inputs = %+v, %v", files, err)
	}
	if again, _ := s2.ResolveInputs(dir); len(again) != 0 {
		t.Errorf("documents read twice: %+v", again)
	}
	for _, bad := range []string{"../a.md", "/etc/passwd", "docs/../../a.md", `""`} {
		if _, err := Parse([]byte(strings.Replace(documentsSuite, "docs/a.md", bad, 1))); err == nil {
			t.Errorf("document path %q accepted", bad)
		}
	}
	if _, err := Parse([]byte(strings.Replace(documentsSuite, "  - docs/a.md\n", "  - docs/a.md\n  - docs/a.md\n", 1))); err == nil {
		t.Error("duplicate document accepted")
	}
}
