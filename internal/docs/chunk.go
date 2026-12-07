package docs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ChunkerVersion changes whenever chunk boundaries could move for the same
// document, so stored collections know to reindex.
const ChunkerVersion = 1

// ChunkOptions sizes chunks in estimated tokens. Without a tokenizer for the
// active model, a token is estimated as four bytes of text, which overstates
// the count for English prose and so stays inside a model's context budget.
type ChunkOptions struct {
	MaxTokens     int // a chunk never exceeds this estimate
	OverlapTokens int // trailing lines repeated at the start of the next chunk
}

// DefaultChunkOptions sits inside the PRD's 350–600 token target with a
// 50–100 token overlap.
var DefaultChunkOptions = ChunkOptions{MaxTokens: 500, OverlapTokens: 75}

const bytesPerToken = 4

// EstimateTokens is the conservative token estimate used for chunking and
// context budgets.
func EstimateTokens(s string) int { return (len(s) + bytesPerToken - 1) / bytesPerToken }

// Chunk is a retrievable piece of one unit. Its locator is exact: the line
// range (or page) it was cut from, never wider.
type Chunk struct {
	ID      string  `json:"id"`
	Unit    int     `json:"unit"` // index into Document.Units
	Locator Locator `json:"locator"`
	Text    string  `json:"text"`
	// First and Last are the chunk's piece range within its unit (lines,
	// with over-long lines split). Overlapping ranges mean overlapping text,
	// for every format, including PDF pages whose line numbers are not shown.
	First int `json:"-"`
	Last  int `json:"-"`
}

// ChunkDocument splits every unit of doc into chunks. The result depends only
// on the document's bytes, the parser version and opts, so the same file
// always yields the same chunk IDs.
func ChunkDocument(doc *Document, opts ChunkOptions) []Chunk {
	if opts.MaxTokens <= 0 {
		opts = DefaultChunkOptions
	}
	if opts.OverlapTokens < 0 || opts.OverlapTokens >= opts.MaxTokens/2 {
		opts.OverlapTokens = opts.MaxTokens / 5
	}
	maxBytes := opts.MaxTokens * bytesPerToken
	overlapBytes := opts.OverlapTokens * bytesPerToken

	var out []Chunk
	for ui, u := range doc.Units {
		// Lines longer than a chunk are split into pieces that all keep the
		// same line number, so even a one-line paragraph cites correctly.
		type piece struct {
			line int // 1-based line within the source; 0 for PDF
			text string
		}
		var pieces []piece
		for li, l := range u.Lines {
			n := 0
			if u.Locator.Page == 0 {
				n = u.Locator.StartLine + li
			}
			for _, p := range splitLong(l, maxBytes) {
				pieces = append(pieces, piece{n, p})
			}
		}

		i := 0
		for i < len(pieces) {
			size := 0
			j := i
			for j < len(pieces) {
				add := len(pieces[j].text) + 1
				if j > i && size+add > maxBytes {
					break
				}
				size += add
				j++
			}
			seg := pieces[i:j]
			var b strings.Builder
			for k, p := range seg {
				if k > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(p.text)
			}
			text := b.String()
			if strings.TrimSpace(text) != "" {
				loc := Locator{Page: u.Locator.Page, Heading: u.Locator.Heading}
				if loc.Page == 0 {
					loc.StartLine, loc.EndLine = seg[0].line, seg[len(seg)-1].line
				}
				out = append(out, Chunk{
					ID:      chunkID(doc.Digest, ui, i, text),
					Unit:    ui,
					Locator: loc,
					Text:    text,
					First:   i,
					Last:    j - 1,
				})
			}
			if j >= len(pieces) {
				break
			}
			// Step back over whole trailing pieces for the overlap, always
			// advancing by at least one piece so the loop terminates.
			next := j
			back := 0
			for next-1 > i && back+len(pieces[next-1].text)+1 <= overlapBytes {
				back += len(pieces[next-1].text) + 1
				next--
			}
			i = next
		}
	}
	return out
}

// splitLong cuts s into pieces of at most max bytes, preferring a space as the
// cut point and never splitting a UTF-8 sequence.
func splitLong(s string, max int) []string {
	if len(s) <= max {
		return []string{s}
	}
	var out []string
	for len(s) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if sp := strings.LastIndexByte(s[:cut], ' '); sp > max/2 {
			cut = sp + 1
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

func chunkID(docDigest string, unit, piece int, text string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\x00%d\x00", docDigest, ParserVersion, ChunkerVersion, unit, piece)
	h.Write([]byte(text))
	return "c_" + hex.EncodeToString(h.Sum(nil))[:24]
}
