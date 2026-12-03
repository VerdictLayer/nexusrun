package attach

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Citation is one "line N: quote" in an answer that does not hold up.
type Citation struct {
	Line   int    // the line number the answer gave
	Quote  string // what it quoted
	Actual []int  // lines where the quote does appear; empty if nowhere
	Unseen bool   // the line was not part of what the model was shown
}

func (c Citation) String() string {
	switch {
	case c.Unseen:
		return fmt.Sprintf("line %d was not in the part of the input the model saw", c.Line)
	case len(c.Actual) == 0:
		return fmt.Sprintf("line %d: the quoted text %q does not appear in the input", c.Line, short(c.Quote))
	default:
		var at []string
		for _, n := range c.Actual {
			at = append(at, strconv.Itoa(n))
		}
		return fmt.Sprintf("line %d: the quoted text is on line %s", c.Line, strings.Join(at, ", "))
	}
}

// citeRE matches an evidence bullet: "- line 12: text", "* Line 12 - text",
// "12: text". Only bullets and line starts are considered, so a number in
// prose is not mistaken for a citation.
var citeRE = regexp.MustCompile(`(?im)^[ \t]*(?:[-*•][ \t]*)?(?:line[ \t]*)?(\d{1,7})[ \t]*[:\-–][ \t]*(.+)$`)

// minQuote is the shortest quote worth checking; shorter fragments match
// too many lines to say anything.
const minQuote = 8

// CheckCitations compares every "line N: quote" in answer with the input
// the model was shown and returns the ones that do not match. It cannot
// tell whether a citation is relevant, only whether it is real. checked is
// how many citations were long enough to compare.
func (r Result) CheckCitations(answer string) (checked int, bad []Citation) {
	if len(r.lines) == 0 {
		return 0, nil
	}
	for _, m := range citeRE.FindAllStringSubmatch(answer, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n == 0 {
			continue
		}
		q := normalize(m[2])
		if len(q) < minQuote {
			continue
		}
		checked++
		if n < r.FirstLine || n > r.LastLine {
			bad = append(bad, Citation{Line: n, Quote: m[2], Unseen: true})
			continue
		}
		if strings.Contains(normalize(r.lines[n-1]), q) {
			continue
		}
		c := Citation{Line: n, Quote: m[2]}
		for i := r.FirstLine - 1; i < r.LastLine; i++ {
			if strings.Contains(normalize(r.lines[i]), q) {
				c.Actual = append(c.Actual, i+1)
				if len(c.Actual) == 3 {
					break
				}
			}
		}
		bad = append(bad, c)
	}
	return checked, bad
}

var spaceRE = regexp.MustCompile(`\s+`)

// normalize folds case and whitespace and drops wrapping quotes, backticks
// and a trailing ellipsis, which models add when quoting.
func normalize(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "…"), "...")
	s = strings.Trim(s, "\"'`“”‘’ ")
	return strings.ToLower(spaceRE.ReplaceAllString(s, " "))
}

func short(s string) string {
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}
