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
