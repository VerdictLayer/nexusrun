package docs

import (
	"fmt"
	"unicode/utf8"
)

// SearchOptions bound retrieval.
type SearchOptions struct {
	Candidates  int // chunks scored before selection (PRD: 20)
	Max         int // evidence returned (PRD: up to 8)
	PerDocument int // most evidence from one document, so one long file cannot crowd out the rest
	TokenBudget int // estimated tokens of evidence text allowed; 0 means no limit
	// MinRelative drops candidates scoring below this fraction of the best
	// one. Passages that share only a common word with the question would
	// otherwise fill the model's context with distractors and slow every
	// answer. It is a ranking heuristic, tuned on evaluation fixtures.
	MinRelative float64
}

// DefaultSearchOptions follow the PRD's initial values.
var DefaultSearchOptions = SearchOptions{Candidates: 20, Max: 8, PerDocument: 4, MinRelative: 0.25}

// MaxQuestionBytes is the PRD's question input limit.
const MaxQuestionBytes = 4 << 10

// Evidence is one retrieved excerpt. ID is local to this query ("E1", "E2",
// ...) and is the only handle a model is given; the runtime maps it back to
// the chunk, document revision and locator.
type Evidence struct {
	ID       string  `json:"id"`
	ChunkID  string  `json:"chunkId"`
	DocID    string  `json:"documentId"`
	DocName  string  `json:"document"`
	DocTitle string  `json:"documentTitle,omitempty"`
	Revision string  `json:"revision"` // content digest of the document
	Locator  Locator `json:"locator"`
	Cite     string  `json:"cite"` // "guide.pdf · p. 12", derived from metadata
	Text     string  `json:"text"`
	Score    float64 `json:"score"`
	Rank     int     `json:"rank"`
}

// SearchResult is the outcome of one retrieval.
type SearchResult struct {
	Question   string     `json:"question"`
	Generation int        `json:"generation"`
	Evidence   []Evidence `json:"evidence"`
	// Omitted counts relevant chunks left out because they did not fit the
	// token budget; the caller must say the context was insufficient rather
	// than imply it saw everything.
	Omitted int `json:"omitted,omitempty"`
	// Unmatched lists the question's content words that occur nowhere in
	// the collection. A question about a "boiler" in documents that never
	// mention one cannot be answered from them, however well other words
	// match.
	Unmatched []string `json:"unmatched,omitempty"`
}

// Search retrieves evidence for question from this snapshot only. Overlapping
// chunks of the same document are collapsed to the best one, at most
// PerDocument excerpts come from one document, and selection stops at Max or
// the token budget. An empty result means no chunk shares a term with the
// question: the caller answers "insufficient evidence" without a model.
func (snap *Snapshot) Search(question string, o SearchOptions) (*SearchResult, error) {
	if len(question) > MaxQuestionBytes {
		return nil, fmt.Errorf("questions are limited to %d bytes", MaxQuestionBytes)
	}
	if !utf8.ValidString(question) {
		return nil, fmt.Errorf("the question is not valid UTF-8")
	}
	if o.Candidates <= 0 {
		o.Candidates = DefaultSearchOptions.Candidates
	}
	if o.Max <= 0 {
		o.Max = DefaultSearchOptions.Max
	}
	if o.PerDocument <= 0 {
		o.PerDocument = o.Max
	}
	res := &SearchResult{Question: question, Generation: snap.Meta.Generation, Evidence: []Evidence{},
		Unmatched: snap.Index.Unmatched(question)}
	perDoc := map[string]int{}
	var picked []StoredChunk
	tokens := 0
	hits := snap.Index.Search(question, o.Candidates)
	for rank, h := range hits {
		if h.Chunk < 0 || h.Chunk >= len(snap.Chunks) {
			continue // index and chunks disagree; never index out of range
		}
		if o.MinRelative > 0 && h.Score < o.MinRelative*hits[0].Score {
			break // hits are sorted, so the rest are weaker still
		}
		sc := snap.Chunks[h.Chunk]
		if overlapsAny(sc, picked) || perDoc[sc.Doc] >= o.PerDocument {
			continue
		}
		if len(res.Evidence) >= o.Max {
			break
		}
		cost := EstimateTokens(sc.Chunk.Text)
		if o.TokenBudget > 0 && tokens+cost > o.TokenBudget {
			res.Omitted++
			continue
		}
		doc, ok := snap.Doc(sc.Doc)
		if !ok {
			continue
		}
		tokens += cost
		perDoc[sc.Doc]++
		picked = append(picked, sc)
		res.Evidence = append(res.Evidence, Evidence{
			ID:       fmt.Sprintf("E%d", len(res.Evidence)+1),
			ChunkID:  sc.Chunk.ID,
			DocID:    doc.ID,
			DocName:  doc.Name,
			DocTitle: doc.Title,
			Revision: doc.Digest,
			Locator:  sc.Chunk.Locator,
			Cite:     doc.Name + " · " + sc.Chunk.Locator.String(),
			Text:     sc.Chunk.Text,
			Score:    h.Score,
			Rank:     rank + 1,
		})
	}
	return res, nil
}

// overlapsAny reports whether c shares source text with an already picked
// chunk of the same unit, so overlapping neighbours count once.
func overlapsAny(c StoredChunk, picked []StoredChunk) bool {
	for _, p := range picked {
		if p.Doc == c.Doc && p.Chunk.Unit == c.Chunk.Unit &&
			c.Chunk.First <= p.Chunk.Last && p.Chunk.First <= c.Chunk.Last {
			return true
		}
	}
	return false
}
