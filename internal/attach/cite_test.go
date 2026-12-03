package attach

import (
	"strings"
	"testing"
)

const appLog = `starting
loading config
WARN pool exhausted waiting=3
ERROR GET /orders/1190 500: acquire connection: deadline exceeded
ERROR GET /orders/1191 500: acquire connection: deadline exceeded
job finished`

func TestCheckCitations(t *testing.T) {
	r, err := Format("app.log", []byte(appLog), Options{})
	if err != nil {
		t.Fatal(err)
	}
	answer := `Summary: pool exhausted.

Evidence:
- line 3: WARN pool exhausted waiting=3
- line 5: ERROR GET /orders/1190 500: acquire connection: deadline exceeded
- 6: "ERROR GET /orders/1191 500"
- line 4: ERROR GET /orders/1190 500…
- line 2: the database was on fire
- line 9: job finished cleanly

Likely causes: the nightly job held 9 connections at 10: 30.`
	checked, got := r.CheckCitations(answer)
	if checked != 6 {
		t.Errorf("checked %d citations, want 6", checked)
	}
	want := []string{
		"line 5: the quoted text is on line 4",
		"line 6: the quoted text is on line 5",
		`line 2: the quoted text "the database was on fire" does not appear in the input`,
		"line 9 was not in the part of the input the model saw",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d problems: %v", len(got), got)
	}
	for i, w := range want {
		if got[i].String() != w {
			t.Errorf("problem %d = %q, want %q", i, got[i], w)
		}
	}
}

func TestCheckCitationsAfterTruncation(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("routine line padding padding\n")
	}
	b.WriteString("FATAL out of memory\n")
	r, _ := Format("big.log", []byte(b.String()), Options{MaxBytes: 300})
	if _, got := r.CheckCitations("- line 201: FATAL out of memory"); len(got) != 0 {
		t.Fatalf("valid citation flagged: %v", got)
	}
	if _, got := r.CheckCitations("- line 3: routine line padding padding"); len(got) != 1 || !got[0].Unseen {
		t.Fatalf("unseen line not flagged: %v", got)
	}
}
