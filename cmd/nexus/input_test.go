package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachInput(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "app.log")
	os.WriteFile(log, []byte("start\nERROR token=abc123secret\n"), 0o644)
	p, _, err := attachInput("What failed?", log, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "2: ERROR token=[REDACTED]") || strings.Contains(p, "abc123secret") || !strings.HasSuffix(p, "What failed?") {
		t.Fatalf("prompt = %q", p)
	}
	empty := filepath.Join(dir, "empty.log")
	os.WriteFile(empty, nil, 0o644)
	for _, bad := range []string{empty, dir, filepath.Join(dir, "missing.log")} {
		if _, _, err := attachInput("", bad, 0); err == nil {
			t.Errorf("attachInput(%s) accepted", bad)
		}
	}
}
