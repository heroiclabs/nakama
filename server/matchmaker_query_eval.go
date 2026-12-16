// Copyright 2026 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"math"
	"regexp/syntax"
	"strings"
	"time"

	"github.com/blevesearch/vellum/regexp"
	"github.com/blugelabs/bluge"
	"github.com/blugelabs/bluge/analysis"
	"github.com/blugelabs/bluge/numeric"
	segment "github.com/blugelabs/bluge_segment_api"
)

// The matchmaker reverse-precision check ("does ticket B's query match ticket A?") used to run a full Bluge search
// constrained by `_id:A` for every uncached pair. The types below answer the same question directly against the
// indexed terms of a single document, without touching the index.
//
// Equivalence with Bluge is the goal, so the evaluator works on the exact terms Bluge indexes for the document and
// mirrors the matching rules of the Bluge searchers it replaces. Any query shape it does not explicitly support makes
// compilation fail, and callers fall back to the original index search.

// matchmakerDefaultSearchField mirrors bluge.DefaultConfig's DefaultSearchField, used by queries without a field.
const matchmakerDefaultSearchField = "_all"

// matchmakerEvalField holds every indexed term of one document field, as Bluge indexes them.
type matchmakerEvalField struct {
	terms []string
	ints  []int64
}

// matchmakerEvalDoc is an immutable term view of a single indexed matchmaker ticket document.
type matchmakerEvalDoc struct {
	fields map[string]*matchmakerEvalField
}

// newMatchmakerEvalDoc builds the term view of a document produced by MapMatchmakerIndex. It must be called before the
// document is handed to the index writer, since it analyzes the document's fields itself (analysis is idempotent).
func newMatchmakerEvalDoc(doc *bluge.Document) *matchmakerEvalDoc {
	d := &matchmakerEvalDoc{fields: make(map[string]*matchmakerEvalField, len(*doc))}
	for _, field := range *doc {
		if !field.Index() {
			continue
		}
		field.Analyze(0)

		f, ok := d.fields[field.Name()]
		if !ok {
			f = &matchmakerEvalField{}
			d.fields[field.Name()] = f
		}

		var termCount int
		field.EachTerm(func(term segment.FieldTerm) {
			f.terms = append(f.terms, string(term.Term()))
			termCount++
		})

		// Keyword fields index exactly one term. Numeric and date time fields index the full precision value plus one
		// lower precision term per precision step, and their stored value is the full precision prefix coded term.
		if termCount > 1 {
			if v, err := numeric.PrefixCoded(field.Value()).Int64(); err == nil {
				f.ints = append(f.ints, v)
			}
		}
	}
	return d
}

// matchmakerQueryMatcher reports whether a single document matches a compiled query.
type matchmakerQueryMatcher func(d *matchmakerEvalDoc) bool

// compileMatchmakerQueryMatcher compiles a parsed matchmaker query into a single-document matcher. It returns nil if the
// query contains anything the evaluator does not support, or anything for which Bluge would return a search error,
// so that callers fall back to an index search and keep its exact behaviour.
func compileMatchmakerQueryMatcher(q bluge.Query) matchmakerQueryMatcher {
	return compileMatchmakerQuery(q, BlugeKeywordAnalyzer)
}

func compileMatchmakerQuery(q bluge.Query, defaultAnalyzer *analysis.Analyzer) matchmakerQueryMatcher {
	switch q := q.(type) {
	case *bluge.MatchAllQuery:
		return func(*matchmakerEvalDoc) bool { return true }
	case *bluge.MatchNoneQuery:
		return func(*matchmakerEvalDoc) bool { return false }
	case *bluge.BooleanQuery:
		return compileMatchmakerBooleanQuery(q, defaultAnalyzer)
	case *bluge.TermQuery:
		return matchmakerTermMatcher(matchmakerQueryField(q.Field()), q.Term())
	case *bluge.MatchQuery:
		return compileMatchmakerMatchQuery(q, defaultAnalyzer)
	case *bluge.NumericRangeQuery:
		min, inclusiveMin := q.Min()
		max, inclusiveMax := q.Max()
		return matchmakerNumericRangeMatcher(matchmakerQueryField(q.Field()), min, max, inclusiveMin, inclusiveMax)
	case *bluge.DateRangeQuery:
		return compileMatchmakerDateRangeQuery(q)
	case *bluge.RegexpQuery:
		// Mirrors RegexpQuery.Searcher, which drops a leading anchor.
		return matchmakerRegexpMatcher(matchmakerQueryField(q.Field()), strings.TrimPrefix(q.Regexp(), "^"))
	case *bluge.WildcardQuery:
		return matchmakerRegexpMatcher(matchmakerQueryField(q.Field()), matchmakerWildcardRegexpReplacer.Replace(q.Wildcard()))
	default:
		// Phrase, fuzzy, prefix, geo and other queries are not supported.
		return nil
	}
}

func matchmakerQueryField(field string) string {
	if field == "" {
		return matchmakerDefaultSearchField
	}
	return field
}

// compileMatchmakerBooleanQuery mirrors BooleanQuery.Searcher and BooleanSearcher:
//   - no clauses at all matches nothing.
//   - with must clauses: all must match, and should clauses are optional unless a min should count is set.
//   - without must clauses but with should clauses: at least max(minShould, 1) should clauses must match.
//   - with only must not clauses: everything matches except documents matching a must not clause.
//
// In every case no must not clause may match.
func compileMatchmakerBooleanQuery(q *bluge.BooleanQuery, defaultAnalyzer *analysis.Analyzer) matchmakerQueryMatcher {
	musts := compileMatchmakerQueries(q.Musts(), defaultAnalyzer)
	shoulds := compileMatchmakerQueries(q.Shoulds(), defaultAnalyzer)
	mustNots := compileMatchmakerQueries(q.MustNots(), defaultAnalyzer)
	if musts == nil || shoulds == nil || mustNots == nil {
		return nil
	}
	if len(musts) == 0 && len(shoulds) == 0 && len(mustNots) == 0 {
		return func(*matchmakerEvalDoc) bool { return false }
	}

	minShould := q.MinShould()
	requiredShould := minShould
	if len(musts) == 0 && requiredShould < 1 {
		requiredShould = 1
	}

	return func(d *matchmakerEvalDoc) bool {
		for _, m := range mustNots {
			if m(d) {
				return false
			}
		}
		for _, m := range musts {
			if !m(d) {
				return false
			}
		}
		if len(shoulds) == 0 || requiredShould <= 0 {
			return true
		}
		var count int
		for _, m := range shoulds {
			if m(d) {
				count++
				if count >= requiredShould {
					return true
				}
			}
		}
		return false
	}
}

// compileMatchmakerQueries returns nil if any of the queries cannot be compiled, and a non-nil (possibly empty) slice
// otherwise.
func compileMatchmakerQueries(queries []bluge.Query, defaultAnalyzer *analysis.Analyzer) []matchmakerQueryMatcher {
	matchers := make([]matchmakerQueryMatcher, 0, len(queries))
	for _, q := range queries {
		m := compileMatchmakerQuery(q, defaultAnalyzer)
		if m == nil {
			return nil
		}
		matchers = append(matchers, m)
	}
	return matchers
}

// compileMatchmakerMatchQuery mirrors MatchQuery.Searcher without fuzziness: the match text is analyzed into terms,
// and the document must contain any (OR) or all (AND) of them.
func compileMatchmakerMatchQuery(q *bluge.MatchQuery, defaultAnalyzer *analysis.Analyzer) matchmakerQueryMatcher {
	if q.Fuzziness() != 0 {
		return nil
	}
	analyzer := q.Analyzer()
	if analyzer == nil {
		analyzer = defaultAnalyzer
	}
	if analyzer == nil {
		return nil
	}

	field := matchmakerQueryField(q.Field())
	tokens := analyzer.Analyze([]byte(q.Match()))
	if len(tokens) == 0 {
		return func(*matchmakerEvalDoc) bool { return false }
	}
	operator := q.Operator()
	if operator != bluge.MatchQueryOperatorOr && operator != bluge.MatchQueryOperatorAnd {
		// Bluge returns a search error for this query.
		return nil
	}
	terms := make([]matchmakerQueryMatcher, 0, len(tokens))
	for _, token := range tokens {
		terms = append(terms, matchmakerTermMatcher(field, string(token.Term)))
	}
	if len(terms) == 1 {
		return terms[0]
	}

	if operator == bluge.MatchQueryOperatorOr {
		return func(d *matchmakerEvalDoc) bool {
			for _, m := range terms {
				if m(d) {
					return true
				}
			}
			return false
		}
	}
	return func(d *matchmakerEvalDoc) bool {
		for _, m := range terms {
			if !m(d) {
				return false
			}
		}
		return true
	}
}

func matchmakerTermMatcher(field, term string) matchmakerQueryMatcher {
	return func(d *matchmakerEvalDoc) bool {
		f, ok := d.fields[field]
		if !ok {
			return false
		}
		for _, t := range f.terms {
			if t == term {
				return true
			}
		}
		return false
	}
}

// matchmakerNumericRangeMatcher mirrors NewNumericRangeSearcher's bound handling.
func matchmakerNumericRangeMatcher(field string, min, max float64, inclusiveMin, inclusiveMax bool) matchmakerQueryMatcher {
	var minInt64 int64
	if math.IsInf(min, -1) {
		minInt64 = math.MinInt64
	} else {
		minInt64 = numeric.Float64ToInt64(min)
	}
	var maxInt64 int64
	if math.IsInf(max, 1) {
		maxInt64 = math.MaxInt64
	} else {
		maxInt64 = numeric.Float64ToInt64(max)
	}
	if !inclusiveMin && minInt64 != math.MaxInt64 {
		minInt64++
	}
	if !inclusiveMax && maxInt64 != math.MinInt64 {
		maxInt64--
	}

	return func(d *matchmakerEvalDoc) bool {
		f, ok := d.fields[field]
		if !ok {
			return false
		}
		for _, v := range f.ints {
			if v >= minInt64 && v <= maxInt64 {
				return true
			}
		}
		return false
	}
}

// compileMatchmakerDateRangeQuery mirrors DateRangeQuery.Searcher, including its endpoint conversion.
func compileMatchmakerDateRangeQuery(q *bluge.DateRangeQuery) matchmakerQueryMatcher {
	start, inclusiveStart := q.Start()
	end, inclusiveEnd := q.End()

	min := math.Inf(-1)
	max := math.Inf(1)
	if !start.IsZero() {
		if !matchmakerDatetimeCompatible(start) {
			// Bluge returns a search error for this query.
			return nil
		}
		min = numeric.Int64ToFloat64(start.UnixNano())
	}
	if !end.IsZero() {
		if !matchmakerDatetimeCompatible(end) {
			// Bluge returns a search error for this query.
			return nil
		}
		max = numeric.Int64ToFloat64(end.UnixNano())
	}

	return matchmakerNumericRangeMatcher(matchmakerQueryField(q.Field()), min, max, inclusiveStart, inclusiveEnd)
}

func matchmakerDatetimeCompatible(t time.Time) bool {
	return !t.Before(time.Unix(0, math.MinInt64)) && !t.After(time.Unix(0, math.MaxInt64))
}

// matchmakerWildcardRegexpReplacer is a copy of Bluge's wildcard to regexp conversion.
var matchmakerWildcardRegexpReplacer = strings.NewReplacer(
	// characters in the wildcard that must
	// be escaped in the regexp
	"+", `\+`,
	"(", `\(`,
	")", `\)`,
	"^", `\^`,
	"$", `\$`,
	".", `\.`,
	"{", `\{`,
	"}", `\}`,
	"[", `\[`,
	"]", `\]`,
	`|`, `\|`,
	`\`, `\\`,
	// wildcard characters
	"*", ".*",
	"?", ".")

// matchmakerRegexpMatcher mirrors NewRegexpStringSearcher: the pattern is compiled into the same vellum automaton, and
// a term matches if the automaton accepts it in full and it is within the literal prefix key range Bluge scans.
func matchmakerRegexpMatcher(field, pattern string) matchmakerQueryMatcher {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// Bluge returns a search error for this query.
		return nil
	}
	re, err := regexp.NewParsedWithLimit(pattern, parsed, regexp.DefaultLimit)
	if err != nil {
		// Bluge returns a search error for this query.
		return nil
	}

	var prefixBeg, prefixEnd string
	if prefix := matchmakerRegexpLiteralPrefix(parsed); prefix != "" {
		prefixBeg = prefix
		prefixEnd = string(matchmakerIncrementBytes([]byte(prefix)))
	}

	return func(d *matchmakerEvalDoc) bool {
		f, ok := d.fields[field]
		if !ok {
			return false
		}
		for _, t := range f.terms {
			if prefixBeg != "" && (t < prefixBeg || t >= prefixEnd) {
				continue
			}
			if re.MatchesRegex(t) {
				return true
			}
		}
		return false
	}
}

// matchmakerRegexpLiteralPrefix is a copy of Bluge's regexp literal prefix extraction.
func matchmakerRegexpLiteralPrefix(s *syntax.Regexp) string {
	// traverse the left-most branch in the parse tree as long as the
	// node represents a concatenation
	for s != nil && s.Op == syntax.OpConcat {
		if len(s.Sub) < 1 {
			return ""
		}

		s = s.Sub[0]
	}

	if s.Op == syntax.OpLiteral && (s.Flags&syntax.FoldCase == 0) {
		return string(s.Rune)
	}

	return "" // no literal prefix
}

// matchmakerIncrementBytes is a copy of Bluge's key range upper bound computation.
func matchmakerIncrementBytes(in []byte) []byte {
	rv := make([]byte, len(in))
	copy(rv, in)
	for i := len(rv) - 1; i >= 0; i-- {
		rv[i]++
		if rv[i] != 0 {
			// didn't overflow, so stop
			break
		}
	}
	return rv
}
