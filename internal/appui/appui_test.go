package appui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const good = `schemaVersion: 1
kind: application-ui
layout: form
title: Log Inspector
inputs:
  - id: log_text
    type: textarea
    label: Paste a log
    bind: input
    maxBytes: 8192
  - id: log_file
    type: file
    label: Or choose a log file
    accept: [".log", ".txt"]
    bind: input
  - id: focus
    type: select
    label: Focus
    bind: prompt
    options:
      - {value: errors, label: Errors only}
      - {value: all, label: Everything}
  - id: detail
    type: number
    label: Detail
    bind: prompt
    min: 1
    max: 3
validation:
  oneOfRequired: [log_text, log_file]
submit: {label: Analyze, action: run}
outputs:
  - {id: result, type: markdown, label: Analysis}
samples:
  - {label: Example, input: log_text, file: samples/app.log}
`

func TestLogInspectorDescriptorLoads(t *testing.T) {
	d, err := Load("../../examples/hub/log-inspector")
	if err != nil || d == nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := d.ReadSample("../../examples/hub/log-inspector", "Failing service"); err != nil {
		t.Fatal(err)
	}
}

func TestParseAndBind(t *testing.T) {
	d, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Bind(map[string]Value{
		"log_file": {Text: "line one\nline two\n", FileName: "../../etc/app.log"},
		"focus":    {Text: "errors"},
		"detail":   {Text: "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(b.Input) != "line one\nline two\n" || b.InputName != "app.log" {
		t.Fatalf("input %q name %q", b.Input, b.InputName)
	}
	if b.Prompt != "Focus: Errors only\nDetail: 2" {
		t.Fatalf("prompt %q", b.Prompt)
	}

	for name, values := range map[string]map[string]Value{
		"both inputs":     {"log_text": {Text: "a"}, "log_file": {Text: "b", FileName: "x.log"}},
		"neither input":   {"focus": {Text: "all"}},
		"unknown field":   {"log_text": {Text: "a"}, "evil": {Text: "x"}},
		"bad option":      {"log_text": {Text: "a"}, "focus": {Text: "rm -rf"}},
		"out of range":    {"log_text": {Text: "a"}, "detail": {Text: "9"}},
		"wrong extension": {"log_file": {Text: "a", FileName: "x.exe"}},
		"binary file":     {"log_file": {Text: "a\x00b", FileName: "x.log"}},
		"too large":       {"log_text": {Text: strings.Repeat("x", MaxInputBytes+1)}},
	} {
		if _, err := d.Bind(values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseRejectsWhatADescriptorMayNotSay(t *testing.T) {
	for name, edit := range map[string]func(string) string{
		"newer schema":  func(s string) string { return strings.Replace(s, "schemaVersion: 1", "schemaVersion: 2", 1) },
		"unknown field": func(s string) string { return s + "script: alert(1)\n" },
		"markup title": func(s string) string {
			return strings.Replace(s, "title: Log Inspector", "title: <img src=x onerror=alert(1)>", 1)
		},
		"unknown type":  func(s string) string { return strings.Replace(s, "type: select", "type: html", 1) },
		"other action":  func(s string) string { return strings.Replace(s, "action: run", "action: shell", 1) },
		"chat layout":   func(s string) string { return strings.Replace(s, "layout: form", "layout: iframe", 1) },
		"escaping file": func(s string) string { return strings.Replace(s, "file: samples/app.log", "file: ../secret", 1) },
		"absolute file": func(s string) string { return strings.Replace(s, "file: samples/app.log", "file: /etc/passwd", 1) },
		"no oneOf": func(s string) string {
			return strings.Replace(s, "  oneOfRequired: [log_text, log_file]\n", "  oneOfRequired: []\n", 1)
		},
		"bad bind": func(s string) string {
			return strings.Replace(s, "bind: prompt\n    options", "bind: tool\n    options", 1)
		},
		"huge maxBytes": func(s string) string { return strings.Replace(s, "maxBytes: 8192", "maxBytes: 99999999", 1) },
		"bad extension": func(s string) string { return strings.Replace(s, `".txt"`, `"*"`, 1) },
		"html output":   func(s string) string { return strings.Replace(s, "type: markdown", "type: html", 1) },
		"two outputs": func(s string) string {
			return s[:strings.Index(s, "samples:")] + "  - {id: other, type: text, label: Other}\n"
		},
		"min above max":  func(s string) string { return strings.Replace(s, "min: 1", "min: 5", 1) },
		"options on box": func(s string) string { return strings.Replace(s, "type: select", "type: checkbox", 1) },
	} {
		if _, err := Parse([]byte(edit(good))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSampleMustStayInsideTheApp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	// Missing sample file.
	if _, err := Load(dir); err == nil {
		t.Fatal("missing sample accepted")
	}
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("secret"), 0o644)
	os.MkdirAll(filepath.Join(dir, "samples"), 0o755)
	if err := os.Symlink(outside, filepath.Join(dir, "samples", "app.log")); err != nil {
		t.Skip(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("sample through a symlink accepted")
	}
	os.Remove(filepath.Join(dir, "samples", "app.log"))
	os.WriteFile(filepath.Join(dir, "samples", "app.log"), []byte("ok\n"), 0o644)
	if _, err := Load(dir); err != nil {
		t.Fatal(err)
	}
}

func TestGenericIsValid(t *testing.T) {
	if err := Generic("Some app").Validate(); err != nil {
		t.Fatal(err)
	}
}

const docsUI = `schemaVersion: 1
kind: application-ui
layout: form
title: PrivateDocs
inputs:
  - id: collection
    type: collection
    label: Documents
    bind: collection
    sampleDocuments: samples/documents
  - id: question
    type: textarea
    label: Question
    bind: prompt
    required: true
submit: {label: Ask, action: run}
outputs:
  - {id: answer, type: answer, label: Answer}
`

func TestCollectionInput(t *testing.T) {
	d, err := Parse([]byte(docsUI))
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Bind(map[string]Value{"collection": {Text: "col_0123456789abcdef"}, "question": {Text: "What is the lockout code?"}})
	if err != nil || b.Collection != "col_0123456789abcdef" || b.Prompt != "What is the lockout code?" || b.Input != nil {
		t.Fatalf("bound %+v, %v", b, err)
	}
	for name, vals := range map[string]map[string]Value{
		"no collection": {"question": {Text: "q"}},
		"bad id":        {"collection": {Text: "../x"}, "question": {Text: "q"}},
		"no question":   {"collection": {Text: "col_0123456789abcdef"}},
	} {
		if _, err := d.Bind(vals); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bad := map[string]string{
		"two collections": strings.Replace(docsUI, "  - id: question", "  - id: other\n    type: collection\n    label: Other\n    bind: collection\n  - id: question", 1),
		"prompt-bound":    strings.Replace(docsUI, "bind: collection", "bind: prompt", 1),
		"text output":     strings.Replace(docsUI, "type: answer", "type: text", 1),
		"escaping folder": strings.Replace(docsUI, "samples/documents", "../documents", 1),
		"with attachment": strings.Replace(docsUI, "submit:", "  - id: f\n    type: file\n    label: F\n    accept: [\".txt\"]\n    bind: input\nsubmit:", 1),
		"answer alone":    strings.Replace(strings.Replace(docsUI, "type: collection", "type: text", 1), "bind: collection", "bind: prompt", 1),
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSampleDocumentFiles(t *testing.T) {
	d, _ := Parse([]byte(docsUI))
	dir := t.TempDir()
	sd := filepath.Join(dir, "samples", "documents")
	os.MkdirAll(filepath.Join(sd, "sub"), 0o755)
	os.WriteFile(filepath.Join(sd, "b.md"), []byte("# B"), 0o644)
	os.WriteFile(filepath.Join(sd, "a.pdf"), []byte("%PDF"), 0o644)
	os.WriteFile(filepath.Join(sd, "run.sh"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("x"), 0o644)
	os.Symlink(filepath.Join(dir, "secret.txt"), filepath.Join(sd, "link.txt"))
	got, err := d.SampleDocumentFiles(dir)
	if err != nil || strings.Join(got, ",") != "samples/documents/a.pdf,samples/documents/b.md" {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestPrivateDocsDescriptorLoads(t *testing.T) {
	const dir = "../../examples/hub/private-docs"
	d, err := Load(dir)
	if err != nil || d == nil || d.CollectionInput() == nil {
		t.Fatalf("load: %v", err)
	}
	files, err := d.SampleDocumentFiles(dir)
	if err != nil || len(files) != 3 {
		t.Fatalf("sample documents %v, %v", files, err)
	}
	for _, s := range d.Samples {
		if _, err := d.ReadSample(dir, s.Label); err != nil {
			t.Error(err)
		}
	}
}
