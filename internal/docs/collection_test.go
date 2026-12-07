package docs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenizeKeepsIdentifiers(t *testing.T) {
	got := strings.Join(Tokenize("Pump P-101: error E4007, LOTO-9921 at v2.4.1. Café!"), " ")
	want := "pump p 101 p101 error e4007 loto 9921 loto9921 at v2 4 1 v241 cafe"
	if got != want {
		t.Errorf("Tokenize = %q\nwant       %q", got, want)
	}
}

func TestBM25Ranking(t *testing.T) {
	ix := BuildIndex([]string{
		"general safety rules for the plant floor",
		"inspect pump P-101 seal every 30 days",
		"pump P-202 seal inspection is quarterly",
		"error code E4007 means the seal of pump P-101 is worn",
	})
	hits := ix.Search("What does E4007 mean?", 10)
	if len(hits) == 0 || hits[0].Chunk != 3 {
		t.Fatalf("E4007 hits = %+v", hits)
	}
	hits = ix.Search("p101 seal", 10)
	if len(hits) < 2 || (hits[0].Chunk != 1 && hits[0].Chunk != 3) {
		t.Errorf("p101 hits = %+v", hits)
	}
	for _, h := range hits {
		if h.Chunk == 0 {
			t.Error("a chunk with no query term was returned")
		}
	}
	// Question words alone do not drag in unrelated chunks.
	if hits := ix.Search("What does E4007 mean for the pump?", 10); len(hits) == 0 || hits[0].Chunk != 3 {
		t.Errorf("question hits = %+v", hits)
	}
	if hits := ix.Search("what is the", 10); len(hits) == 0 {
		t.Error("a query of only stopwords must still search them")
	}
	if hits := ix.Search("unrelated zebra", 10); len(hits) != 0 {
		t.Errorf("no-match query returned %+v", hits)
	}
	// Deterministic order, including ties.
	a, b := ix.Search("seal pump", 10), ix.Search("seal pump", 10)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Error("ranking is not deterministic")
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "docs"))
}

func mustDoc(t *testing.T, name, src string) *Document {
	t.Helper()
	d, err := ParseBytes(name, []byte(src), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCollectionLifecycle(t *testing.T) {
	s := newTestStore(t)
	m, err := s.Create("Manuals")
	if err != nil {
		t.Fatal(err)
	}
	pdfDoc, err := ParseBytes("manual.pdf", readFixture(t, "manual.pdf"), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Import(m.ID, []*Document{
		pdfDoc,
		mustDoc(t, "sop.md", "# Lockout\nUse lockout code LOTO-9921 before service.\n# Torque\nBolt B-17 takes 45 Nm."),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 2 || res.Meta.Documents != 2 || res.Meta.Generation != 2 {
		t.Fatalf("import = %+v", res)
	}
	if res.Added[0].Pages != 3 || fmt.Sprint(res.Added[0].EmptyPages) != "[2]" || res.Added[1].Lines != 4 {
		t.Errorf("records = %+v", res.Added)
	}

	// Duplicate bytes are reported, not added.
	res, err = s.Import(m.ID, []*Document{mustDoc(t, "copy-of-sop.md", "# Lockout\nUse lockout code LOTO-9921 before service.\n# Torque\nBolt B-17 takes 45 Nm.")})
	if err != nil || len(res.Added) != 0 || len(res.Duplicates) != 1 {
		t.Fatalf("duplicate import = %+v, %v", res, err)
	}

	snap, err := s.Snapshot(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	r, err := snap.Search("What is the lockout code?", DefaultSearchOptions)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Evidence) == 0 || r.Evidence[0].DocName != "sop.md" || !strings.Contains(r.Evidence[0].Text, "LOTO-9921") {
		t.Fatalf("lockout evidence = %+v", r.Evidence)
	}
	if r.Evidence[0].ID != "E1" || r.Evidence[0].Cite != "sop.md · lines 1–2 · Lockout" {
		t.Errorf("evidence identity = %q %q", r.Evidence[0].ID, r.Evidence[0].Cite)
	}
	r, _ = snap.Search("E4007", DefaultSearchOptions)
	if len(r.Evidence) != 1 || r.Evidence[0].Cite != "manual.pdf · p. 3" {
		t.Fatalf("pdf evidence = %+v", r.Evidence)
	}
	if r, _ := snap.Search("zebra migration", DefaultSearchOptions); len(r.Evidence) != 0 {
		t.Errorf("absent topic returned evidence: %+v", r.Evidence)
	}

	// Removing a document removes it from new results.
	pdfID := r.Evidence[0].DocID
	if err := s.Remove(m.ID, pdfID); err != nil {
		t.Fatal(err)
	}
	snap2, _ := s.Snapshot(m.ID)
	if r, _ := snap2.Search("E4007", DefaultSearchOptions); len(r.Evidence) != 0 {
		t.Errorf("removed document still retrieved: %+v", r.Evidence)
	}
	// The earlier snapshot is unaffected: readers keep a consistent view.
	if r, _ := snap.Search("E4007", DefaultSearchOptions); len(r.Evidence) != 1 {
		t.Error("an open snapshot changed underneath its reader")
	}
	if err := s.Remove(m.ID, pdfID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second remove: %v", err)
	}

	list, _ := s.List()
	if len(list) != 1 || list[0].Name != "Manuals" || list[0].Documents != 1 {
		t.Errorf("list = %+v", list)
	}
	if err := s.Delete(m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted collection: %v", err)
	}
	if entries, _ := os.ReadDir(s.Root); len(entries) != 0 {
		t.Errorf("delete left %v", entries)
	}
}

func TestOnlyTwoGenerationsAreKept(t *testing.T) {
	s := newTestStore(t)
	m, _ := s.Create("c")
	for i := 0; i < 5; i++ {
		if _, err := s.Import(m.ID, []*Document{mustDoc(t, fmt.Sprintf("d%d.txt", i), fmt.Sprintf("document number %d", i))}); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(s.Root, m.ID))
	var gens []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gen-") {
			gens = append(gens, e.Name())
		}
	}
	if fmt.Sprint(gens) != "[gen-000005 gen-000006]" {
		t.Errorf("generations = %v", gens)
	}
}

func TestFailedImportChangesNothing(t *testing.T) {
	s := newTestStore(t)
	s.Limits.Documents = 2
	m, _ := s.Create("c")
	if _, err := s.Import(m.ID, []*Document{mustDoc(t, "a.txt", "alpha")}); err != nil {
		t.Fatal(err)
	}
	_, err := s.Import(m.ID, []*Document{mustDoc(t, "b.txt", "beta"), mustDoc(t, "c.txt", "gamma")})
	if CodeOf(err) != CodeLimitExceeded {
		t.Fatalf("err = %v", err)
	}
	snap, _ := s.Snapshot(m.ID)
	if len(snap.Docs) != 1 || snap.Meta.Generation != 2 {
		t.Errorf("a failed batch must add nothing: %d docs, gen %d", len(snap.Docs), snap.Meta.Generation)
	}
	if r, _ := snap.Search("beta", DefaultSearchOptions); len(r.Evidence) != 0 {
		t.Error("part of a failed batch became searchable")
	}
}

func TestCrashLeftoversAreHarmless(t *testing.T) {
	s := newTestStore(t)
	m, _ := s.Create("c")
	s.Import(m.ID, []*Document{mustDoc(t, "a.txt", "alpha bravo")})
	dir := filepath.Join(s.Root, m.ID)
	// A crash mid-commit leaves a staging directory and maybe a renamed but
	// never activated generation.
	os.MkdirAll(filepath.Join(dir, ".staging-123"), 0o700)
	os.WriteFile(filepath.Join(dir, ".staging-123", "snapshot.gob"), []byte("partial"), 0o600)
	os.MkdirAll(filepath.Join(dir, "gen-000099"), 0o700)
	snap, err := s.Snapshot(m.ID)
	if err != nil || snap.Meta.Generation != 2 {
		t.Fatalf("snapshot after crash = %v, %v", snap, err)
	}
	if _, err := s.Import(m.ID, []*Document{mustDoc(t, "b.txt", "charlie")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".staging-123")); !os.IsNotExist(err) {
		t.Error("staging leftovers were not cleaned on the next change")
	}
	if _, err := os.Stat(filepath.Join(dir, "gen-000099")); !os.IsNotExist(err) {
		t.Error("an orphan generation was not cleaned")
	}
}

func TestIDsCannotNamePaths(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"../etc", "col_../../x", "/tmp", "col_0123456789abcdeg", "doc_0123456789abcdef", ""} {
		if _, err := s.Snapshot(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Snapshot(%q) = %v", id, err)
		}
		if err := s.Delete(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Delete(%q) = %v", id, err)
		}
	}
	// A real ID from one store is unknown in another (no cross-workspace reach).
	other := newTestStore(t)
	m, _ := s.Create("mine")
	if _, err := other.Snapshot(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("foreign ID: %v", err)
	}
}

func TestSearchSelection(t *testing.T) {
	s := newTestStore(t)
	m, _ := s.Create("c")
	var long strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&long, "Valve inspection step %d checks the valve seat and valve stem.\n", i)
	}
	s.Import(m.ID, []*Document{
		mustDoc(t, "long.txt", long.String()),
		mustDoc(t, "short.txt", "The valve torque is 12 Nm."),
	})
	snap, _ := s.Snapshot(m.ID)
	r, _ := snap.Search("valve", SearchOptions{Candidates: 20, Max: 8, PerDocument: 3})
	perDoc := map[string]int{}
	for i, e := range r.Evidence {
		perDoc[e.DocName]++
		for _, f := range r.Evidence[:i] {
			if f.DocID == e.DocID && e.Locator.StartLine <= f.Locator.EndLine && f.Locator.StartLine <= e.Locator.EndLine {
				t.Errorf("overlapping evidence %s and %s", f.Cite, e.Cite)
			}
		}
	}
	if perDoc["long.txt"] > 3 || perDoc["short.txt"] != 1 {
		t.Errorf("per-document cap: %v", perDoc)
	}
	r, _ = snap.Search("valve", SearchOptions{Max: 8, TokenBudget: 600})
	total := 0
	for _, e := range r.Evidence {
		total += EstimateTokens(e.Text)
	}
	if total > 600 || r.Omitted == 0 {
		t.Errorf("budget: %d tokens used, %d omitted", total, r.Omitted)
	}
	if _, err := snap.Search(strings.Repeat("q", MaxQuestionBytes+1), DefaultSearchOptions); err == nil {
		t.Error("oversized question accepted")
	}
}

func TestReindexKeepsContent(t *testing.T) {
	s := newTestStore(t)
	m, _ := s.Create("c")
	s.Import(m.ID, []*Document{mustDoc(t, "a.md", "# A\nalpha bravo charlie")})
	before, _ := s.Snapshot(m.ID)
	if before.NeedsReindex() {
		t.Error("fresh snapshot needs reindex")
	}
	if err := s.Reindex(m.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Snapshot(m.ID)
	if after.Meta.Generation != before.Meta.Generation+1 || after.Chunks[0].Chunk.ID != before.Chunks[0].Chunk.ID {
		t.Errorf("reindex changed content: %+v vs %+v", after.Chunks, before.Chunks)
	}
}

func TestRelativeCutoffAndUnmatched(t *testing.T) {
	s := newTestStore(t)
	m, _ := s.Create("c")
	var filler strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&filler, "Note %d: the office dress code applies on Fridays.\n\n", i)
	}
	s.Import(m.ID, []*Document{
		mustDoc(t, "sop.md", "# Safety\nLockout code LOTO-9921 is required before service.\n| Pressure | 6 bar |"),
		mustDoc(t, "notes.txt", filler.String()),
	})
	snap, _ := s.Snapshot(m.ID)
	r, _ := snap.Search("What is the lockout code before service?", DefaultSearchOptions)
	if len(r.Evidence) != 1 || r.Evidence[0].DocName != "sop.md" {
		t.Errorf("weak matches should be cut: %d passages, first %s", len(r.Evidence), r.Evidence[0].Cite)
	}
	all, _ := snap.Search("What is the lockout code before service?", SearchOptions{Max: 8})
	if len(all.Evidence) <= 1 {
		t.Error("without the cutoff the weak matches are returned")
	}
	r, _ = snap.Search("What is the boiler pressure limit?", DefaultSearchOptions)
	if fmt.Sprint(r.Unmatched) != "[boiler limit]" {
		t.Errorf("unmatched = %v", r.Unmatched)
	}
	if r, _ := snap.Search("What does the lockout code LOTO-9921 requiring mean?", DefaultSearchOptions); fmt.Sprint(r.Unmatched) != "[mean]" {
		t.Errorf("inflected forms: unmatched = %v", r.Unmatched)
	}
	if r, _ := snap.Search("lockout code LOTO-9921", DefaultSearchOptions); len(r.Unmatched) != 0 {
		t.Errorf("unmatched = %v", r.Unmatched)
	}
}
