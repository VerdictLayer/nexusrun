package docs

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// IndexVersion changes whenever tokenization or the stored index layout
// changes, so stored collections know to reindex.
const IndexVersion = 1

// Tokenize splits text into lowercase search terms. Words are runs of letters
// and digits. Identifiers joined by - _ . / or : are also kept whole without
// their separators, so a search for "P-101", "p101" or "E4007" finds the
// same chunk, and part numbers or error codes are not lost to splitting.
// Common Latin accents are folded ("café" matches "cafe"). There is no
// stemming: exact terms stay exact and ranking stays explainable.
func Tokenize(s string) []string {
	var out []string
	var word, compound []rune
	parts := 0
	flushWord := func() {
		if len(word) > 0 {
			if len(word) <= maxTermRunes {
				out = append(out, string(word))
			}
			compound = append(compound, word...)
			parts++
			word = word[:0]
		}
	}
	flushCompound := func() {
		flushWord()
		if parts > 1 && len(compound) <= maxTermRunes {
			out = append(out, string(compound))
		}
		compound, parts = compound[:0], 0
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			word = append(word, fold(unicode.ToLower(r)))
		case strings.ContainsRune("-_./:", r) && len(word) > 0 && i+1 < len(rs) && (unicode.IsLetter(rs[i+1]) || unicode.IsDigit(rs[i+1])):
			flushWord() // separator inside an identifier: keep building the compound
		default:
			flushCompound()
		}
	}
	flushCompound()
	return out
}

const maxTermRunes = 64

var foldTable = map[rune]rune{
	'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'å': 'a',
	'ç': 'c', 'è': 'e', 'é': 'e', 'ê': 'e', 'ë': 'e',
	'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i', 'ñ': 'n',
	'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ø': 'o',
	'ù': 'u', 'ú': 'u', 'û': 'u', 'ü': 'u', 'ý': 'y', 'ÿ': 'y',
}

func fold(r rune) rune {
	if f, ok := foldTable[r]; ok {
		return f
	}
	return r
}

// posting records how often a term occurs in one chunk.
type posting struct {
	Chunk int32
	TF    int32
}

// Index is a BM25 inverted index over a collection's chunks.
type Index struct {
	Version int
	Terms   map[string][]posting
	Lens    []int32 // terms per chunk
	AvgLen  float64
}

// BM25 parameters: the common defaults, documented rather than tuned.
const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// BuildIndex indexes texts; the position in texts is the chunk number.
func BuildIndex(texts []string) *Index {
	ix := &Index{Version: IndexVersion, Terms: map[string][]posting{}, Lens: make([]int32, len(texts))}
	var total int64
	for c, t := range texts {
		terms := Tokenize(t)
		ix.Lens[c] = int32(len(terms))
		total += int64(len(terms))
		tf := map[string]int32{}
		for _, term := range terms {
			tf[term]++
		}
		for term, n := range tf {
			ix.Terms[term] = append(ix.Terms[term], posting{Chunk: int32(c), TF: n})
		}
	}
	if len(texts) > 0 {
		ix.AvgLen = float64(total) / float64(len(texts))
	}
	return ix
}

// Hit is one scored chunk.
type Hit struct {
	Chunk int
	Score float64
}

// Search ranks chunks for query with BM25 and returns at most k hits with a
// positive score, best first; ties go to the earlier chunk so results are
// deterministic. A chunk matching none of the query terms is never returned.
// The score is a ranking heuristic, not a calibrated confidence.
func (ix *Index) Search(query string, k int) []Hit {
	n := float64(len(ix.Lens))
	if n == 0 || k <= 0 {
		return nil
	}
	seen := map[string]bool{}
	scores := map[int32]float64{}
	terms := Tokenize(query)
	content := 0
	for _, term := range terms {
		if !queryStopwords[term] {
			content++
		}
	}
	for _, term := range terms {
		// Question words ("what does ... mean") match almost every chunk and
		// only add noise. They are dropped from queries, never from the
		// index, and only when the query has other terms to search for.
		if seen[term] || (content > 0 && queryStopwords[term]) {
			continue
		}
		seen[term] = true
		ps := ix.Terms[term]
		if len(ps) == 0 {
			continue
		}
		df := float64(len(ps))
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		for _, p := range ps {
			tf := float64(p.TF)
			norm := 1 - bm25B + bm25B*float64(ix.Lens[p.Chunk])/math.Max(ix.AvgLen, 1)
			scores[p.Chunk] += idf * tf * (bm25K1 + 1) / (tf + bm25K1*norm)
		}
	}
	hits := make([]Hit, 0, len(scores))
	for c, s := range scores {
		if s > 0 {
			hits = append(hits, Hit{Chunk: int(c), Score: s})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Chunk < hits[j].Chunk
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// queryStopwords are English function words dropped from questions before
// ranking. The list is short on purpose: words that can carry meaning in a
// manual ("not", "no", "off", "on") are kept.
var queryStopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a an and are as at be by can could do does did for from
		how i in is it its me my of or please should tell that the their them there these this
		to was we what when where which who whom why will with would you your about`) {
		m[w] = true
	}
	return m
}()
