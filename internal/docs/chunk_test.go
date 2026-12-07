package docs

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func parse(t *testing.T, name, src string) *Document {
	t.Helper()
	doc, err := ParseBytes(name, []byte(src), DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestChunksAreDeterministicAndBounded(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&b, "Line %d of the maintenance manual says to inspect valve %d.\n", i, i)
	}
	doc := parse(t, "manual.txt", b.String())
	opts := ChunkOptions{MaxTokens: 100, OverlapTokens: 20}
	a := ChunkDocument(doc, opts)
	c := ChunkDocument(doc, opts)
	if len(a) < 10 {
		t.Fatalf("expected many chunks, got %d", len(a))
	}
	for i := range a {
		if a[i] != c[i] {
			t.Fatalf("chunk %d differs between runs", i)
		}
		if EstimateTokens(a[i].Text) > opts.MaxTokens {
			t.Errorf("chunk %d is %d tokens", i, EstimateTokens(a[i].Text))
		}
	}
	seen := map[string]bool{}
	for _, ch := range a {
		if seen[ch.ID] {
			t.Errorf("duplicate chunk ID %s", ch.ID)
		}
		seen[ch.ID] = true
	}
}

func TestChunkLocatorsMatchText(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&b, "L%03d some words here to fill the line out a bit\n", i)
	}
	doc := parse(t, "x.txt", b.String())
	chunks := ChunkDocument(doc, ChunkOptions{MaxTokens: 60, OverlapTokens: 15})
	covered := map[int]bool{}
	for i, ch := range chunks {
		lines := strings.Split(ch.Text, "\n")
		if got := ch.Locator.EndLine - ch.Locator.StartLine + 1; got != len(lines) {
			t.Fatalf("chunk %d: locator %+v covers %d lines, text has %d", i, ch.Locator, got, len(lines))
		}
		for k, l := range lines {
			want := fmt.Sprintf("L%03d", ch.Locator.StartLine+k)
			if !strings.HasPrefix(l, want) {
				t.Fatalf("chunk %d line %d = %q, want prefix %s", i, k, l, want)
			}
			covered[ch.Locator.StartLine+k] = true
		}
		if i > 0 && ch.Locator.StartLine > chunks[i-1].Locator.EndLine {
			t.Errorf("chunk %d leaves a gap after chunk %d (no overlap)", i, i-1)
		}
	}
	if len(covered) != 120 {
		t.Errorf("covered %d of 120 lines", len(covered))
	}
}

func TestChunksNeverCrossSections(t *testing.T) {
	src := "# A\n" + strings.Repeat("alpha words\n", 5) + "# B\n" + strings.Repeat("beta words\n", 5)
	doc := parse(t, "s.md", src)
	for _, ch := range ChunkDocument(doc, DefaultChunkOptions) {
		if strings.Contains(ch.Text, "alpha") && strings.Contains(ch.Text, "beta") {
			t.Fatalf("chunk spans two sections: %q", ch.Text)
		}
		if strings.Contains(ch.Text, "beta") && ch.Locator.Heading != "B" {
			t.Errorf("beta chunk heading = %q", ch.Locator.Heading)
		}
	}
}

func TestLongLineIsSplitWithSameLineNumber(t *testing.T) {
	long := strings.Repeat("wörd ", 400) // multi-byte, 2400 bytes
	doc := parse(t, "l.txt", "first\n"+long+"\nlast")
	chunks := ChunkDocument(doc, ChunkOptions{MaxTokens: 100, OverlapTokens: 0})
	var mid int
	for _, ch := range chunks {
		if !utf8.ValidString(ch.Text) {
			t.Fatalf("chunk split a UTF-8 sequence: %q", ch.Text)
		}
		if EstimateTokens(ch.Text) > 100 {
			t.Errorf("chunk is %d tokens", EstimateTokens(ch.Text))
		}
		if ch.Locator.StartLine == 2 && ch.Locator.EndLine == 2 {
			mid++
		}
	}
	if mid < 5 {
		t.Errorf("expected the long line in several chunks, got %d", mid)
	}
}

func TestChunkIDChangesWithContent(t *testing.T) {
	a := ChunkDocument(parse(t, "a.txt", "same words"), DefaultChunkOptions)
	b := ChunkDocument(parse(t, "a.txt", "same words!"), DefaultChunkOptions)
	if a[0].ID == b[0].ID {
		t.Error("different documents produced the same chunk ID")
	}
	c := ChunkDocument(parse(t, "renamed.txt", "same words"), DefaultChunkOptions)
	if a[0].ID != c[0].ID {
		t.Error("chunk ID must depend on content, not the file name")
	}
}
