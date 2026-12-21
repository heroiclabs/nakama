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
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/blugelabs/bluge"
	"github.com/blugelabs/bluge/analysis/analyzer"
)

type matchmakerEvalTestTicket struct {
	index *MatchmakerIndex
	doc   *matchmakerEvalDoc
}

// matchmakerEvalTestIndex indexes the given tickets exactly like the matchmaker does, and builds their eval documents.
func matchmakerEvalTestIndex(t *testing.T, indexes []*MatchmakerIndex) (*bluge.Reader, []matchmakerEvalTestTicket) {
	t.Helper()
	writer, err := bluge.OpenWriter(BlugeInMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	tickets := make([]matchmakerEvalTestTicket, 0, len(indexes))
	for _, index := range indexes {
		doc, err := MapMatchmakerIndex(index.Ticket, index)
		if err != nil {
			t.Fatal(err)
		}
		evalDoc := newMatchmakerEvalDoc(doc)
		if err := writer.Update(bluge.Identifier(index.Ticket), doc); err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, matchmakerEvalTestTicket{index: index, doc: evalDoc})
	}

	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return reader, tickets
}

// assertMatchmakerEvalEquivalent checks the evaluator against an `_id` constrained Bluge search for every ticket.
// It returns false if the query is not supported by the evaluator.
func assertMatchmakerEvalEquivalent(t *testing.T, reader *bluge.Reader, tickets []matchmakerEvalTestTicket, name string, q bluge.Query) bool {
	t.Helper()
	matcher := compileMatchmakerQueryMatcher(q)
	if matcher == nil {
		return false
	}
	for _, ticket := range tickets {
		expected, err := validateMatchSearch(context.Background(), reader, q, ticket.index.Ticket)
		if err != nil {
			t.Fatalf("query %q compiled but search failed: %v", name, err)
		}
		if actual := matcher(ticket.doc); actual != expected {
			t.Fatalf("query %q on ticket %s (%+v): evaluator %v, search %v", name, ticket.index.Ticket, ticket.index.Properties, actual, expected)
		}
	}
	return true
}

var (
	matchmakerEvalTestModes   = []string{"ranked", "casual", "Ranked", "", "a b", "ranked-2"}
	matchmakerEvalTestRegions = []string{"eu", "us", "asia", "eu-west", "EU", "us.east"}
	matchmakerEvalTestDates   = []string{"2026-01-02T15:04:05Z", "2025-06-01T00:00:00Z", "2030-12-31T23:59:59Z"}
)

func matchmakerEvalTestTickets(rng *rand.Rand, n int) []*MatchmakerIndex {
	indexes := make([]*MatchmakerIndex, 0, n)
	for i := range n {
		properties := map[string]any{}
		if rng.Intn(10) > 0 {
			properties["mode"] = matchmakerEvalTestModes[rng.Intn(len(matchmakerEvalTestModes))]
		}
		if rng.Intn(10) > 0 {
			properties["region"] = matchmakerEvalTestRegions[rng.Intn(len(matchmakerEvalTestRegions))]
		}
		if rng.Intn(10) > 0 {
			properties["skill"] = float64(rng.Intn(20)*50) + []float64{0, 0.5, -0.25}[rng.Intn(3)]
		}
		if rng.Intn(3) == 0 {
			properties["level"] = float64(-rng.Intn(5))
		}
		if rng.Intn(3) == 0 {
			properties["since"] = matchmakerEvalTestDates[rng.Intn(len(matchmakerEvalTestDates))]
		}
		if rng.Intn(3) == 0 {
			// Multi-valued and non-string properties, as possible through runtime or cluster extracts.
			properties["tags"] = []any{"t" + fmt.Sprint(rng.Intn(4)), "t" + fmt.Sprint(rng.Intn(4)), float64(rng.Intn(3))}
		}
		if rng.Intn(4) == 0 {
			properties["premium"] = rng.Intn(2) == 0
		}
		var partyID string
		if rng.Intn(3) == 0 {
			partyID = fmt.Sprintf("party%d", rng.Intn(3))
		}
		minCount := 2 + rng.Intn(3)
		indexes = append(indexes, &MatchmakerIndex{
			Ticket:     fmt.Sprintf("ticket%d", i),
			Properties: properties,
			MinCount:   minCount,
			MaxCount:   minCount + rng.Intn(4),
			PartyId:    partyID,
			CreatedAt:  int64(1_700_000_000_000_000_000 + rng.Intn(1000)),
		})
	}
	return indexes
}

func matchmakerEvalTestClause(rng *rand.Rand) string {
	prefix := []string{"", "+", "-"}[rng.Intn(3)]
	var clause string
	switch rng.Intn(20) {
	case 0, 1, 2:
		clause = "properties.mode:" + matchmakerEvalTestQueryString(matchmakerEvalTestModes[rng.Intn(len(matchmakerEvalTestModes))])
	case 3, 4:
		clause = "properties.region:" + matchmakerEvalTestQueryString(matchmakerEvalTestRegions[rng.Intn(len(matchmakerEvalTestRegions))])
	case 5, 6:
		op := []string{">=", ">", "<=", "<", ""}[rng.Intn(5)]
		clause = fmt.Sprintf("properties.skill:%s%v", op, float64(rng.Intn(22)*50-50)+[]float64{0, 0.5, -0.25}[rng.Intn(3)])
	case 7:
		clause = fmt.Sprintf("properties.level:%s%d", []string{">=", "<", ""}[rng.Intn(3)], -rng.Intn(5))
	case 8:
		clause = "properties.region:" + []string{`/eu.*/`, `/.*s/`, `/(?i)eu/`, `/^us/`, `/us\.east/`, `/[a-z]+/`, `/e?u/`}[rng.Intn(7)]
	case 9:
		clause = "properties.mode:" + []string{"rank*", "*ed", "?anked", "*", "ranked-?"}[rng.Intn(5)]
	case 10:
		clause = fmt.Sprintf(`properties.since:%s"%s"`, []string{">=", ">", "<=", "<"}[rng.Intn(4)], matchmakerEvalTestDates[rng.Intn(len(matchmakerEvalTestDates))])
	case 11:
		clause = "properties.tags:" + []string{"t0", "t1", "t3", "1", "2"}[rng.Intn(5)]
	case 12:
		clause = "properties.premium:" + []string{"T", "F", "true"}[rng.Intn(3)]
	case 13:
		clause = fmt.Sprintf("party_id:party%d", rng.Intn(3))
	case 14:
		clause = fmt.Sprintf("min_count:%s%d", []string{">=", "<=", ""}[rng.Intn(3)], 2+rng.Intn(3))
	case 15:
		clause = fmt.Sprintf("properties.missing:%s", []string{"x", ">=1", "/x.*/"}[rng.Intn(3)])
	case 16:
		// Unsupported by the evaluator: phrase and fuzzy queries.
		clause = []string{`properties.mode:"a b"`, "properties.mode:ranked~1"}[rng.Intn(2)]
	case 17:
		clause = []string{"ranked", "eu"}[rng.Intn(2)]
	case 18:
		clause = fmt.Sprintf("ticket:ticket%d", rng.Intn(5))
	case 19:
		clause = fmt.Sprintf("properties.skill:>=%d properties.skill:<=%d", rng.Intn(10)*50, 500+rng.Intn(10)*50)
		return prefix + strings.ReplaceAll(clause, " ", " "+prefix)
	}
	return prefix + clause
}

func matchmakerEvalTestQueryString(value string) string {
	if value == "" || strings.ContainsAny(value, " -") {
		return `"` + value + `"`
	}
	return value
}

func TestMatchmakerQueryEvalDifferential(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	reader, tickets := matchmakerEvalTestIndex(t, matchmakerEvalTestTickets(rng, 200))

	var supported, unsupported int
	for range 1500 {
		clauses := make([]string, 1+rng.Intn(4))
		for i := range clauses {
			clauses[i] = matchmakerEvalTestClause(rng)
		}
		query := strings.Join(clauses, " ")
		parsed, err := ParseQueryString(query)
		if err != nil {
			continue
		}
		if vq, ok := parsed.(ValidatableQuery); ok && vq.Validate() != nil {
			continue
		}
		if assertMatchmakerEvalEquivalent(t, reader, tickets, query, parsed) {
			supported++
		} else {
			unsupported++
		}
	}
	t.Logf("differential queries: %d supported, %d fall back to search", supported, unsupported)
	if supported < 800 {
		t.Fatalf("expected most generated queries to be supported, got %d", supported)
	}
}

func TestMatchmakerQueryEvalConstructed(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	reader, tickets := matchmakerEvalTestIndex(t, matchmakerEvalTestTickets(rng, 100))

	term := func(field, value string) bluge.Query { return bluge.NewTermQuery(value).SetField(field) }
	skillRange := func(min, max float64, incMin, incMax bool) bluge.Query {
		return bluge.NewNumericRangeInclusiveQuery(min, max, incMin, incMax).SetField("properties.skill")
	}
	date := func(s string) time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	queries := map[string]bluge.Query{
		"match all":            bluge.NewMatchAllQuery(),
		"match none":           bluge.NewMatchNoneQuery(),
		"empty boolean":        bluge.NewBooleanQuery(),
		"only must not":        bluge.NewBooleanQuery().AddMustNot(term("properties.mode", "ranked")),
		"must not none":        bluge.NewBooleanQuery().AddMustNot(bluge.NewMatchNoneQuery()),
		"must none":            bluge.NewBooleanQuery().AddMust(bluge.NewMatchNoneQuery()).AddShould(term("properties.region", "eu")),
		"should only":          bluge.NewBooleanQuery().AddShould(term("properties.mode", "ranked"), term("properties.region", "eu")),
		"should min 2":         bluge.NewBooleanQuery().AddShould(term("properties.mode", "ranked"), term("properties.region", "eu"), term("properties.tags", "t1")).SetMinShould(2),
		"should min 4":         bluge.NewBooleanQuery().AddShould(term("properties.mode", "ranked"), term("properties.region", "eu")).SetMinShould(4),
		"must should":          bluge.NewBooleanQuery().AddMust(term("properties.mode", "ranked")).AddShould(term("properties.region", "eu")),
		"must should min1":     bluge.NewBooleanQuery().AddMust(term("properties.mode", "ranked")).AddShould(term("properties.region", "eu")).SetMinShould(1),
		"min should no should": bluge.NewBooleanQuery().AddMust(term("properties.mode", "ranked")).SetMinShould(2),
		"not and min should":   bluge.NewBooleanQuery().AddMustNot(term("properties.mode", "ranked")).SetMinShould(1),
		"nested": bluge.NewBooleanQuery().
			AddMust(bluge.NewBooleanQuery().AddShould(term("properties.region", "eu"), term("properties.region", "us"))).
			AddMustNot(bluge.NewBooleanQuery().AddMust(term("properties.mode", "casual"), skillRange(0, 300, true, true))),
		"many shoulds": bluge.NewBooleanQuery().AddShould(
			term("properties.tags", "t0"), term("properties.tags", "t1"), term("properties.tags", "t2"), term("properties.tags", "t3"),
			term("properties.region", "eu"), term("properties.region", "us"), term("properties.region", "asia"),
			term("properties.mode", "ranked"), term("properties.mode", "casual"), term("properties.mode", ""),
			term("properties.mode", "a b"), term("properties.mode", "ranked-2")).SetMinShould(2),
		"inf range":            skillRange(math.Inf(-1), math.Inf(1), true, true),
		"exclusive range":      skillRange(100, 400, false, false),
		"empty range":          skillRange(400, 100, true, true),
		"point range excl":     skillRange(100, 100, true, false),
		"negative range":       bluge.NewNumericRangeInclusiveQuery(-3, -1, true, true).SetField("properties.level"),
		"min_count range":      bluge.NewNumericRangeInclusiveQuery(3, math.Inf(1), true, true).SetField("min_count"),
		"date open start":      bluge.NewDateRangeInclusiveQuery(time.Time{}, date("2026-06-01T00:00:00Z"), true, false).SetField("properties.since"),
		"date open end":        bluge.NewDateRangeInclusiveQuery(date("2026-01-02T15:04:05Z"), time.Time{}, false, true).SetField("properties.since"),
		"date exact":           bluge.NewDateRangeInclusiveQuery(date("2026-01-02T15:04:05Z"), date("2026-01-02T15:04:05Z"), true, true).SetField("properties.since"),
		"term on _id":          term("_id", "ticket3"),
		"term on numeric":      term("properties.skill", "100"),
		"match and standard":   bluge.NewMatchQuery("a b").SetField("properties.mode").SetAnalyzer(analyzer.NewStandardAnalyzer()).SetOperator(bluge.MatchQueryOperatorAnd),
		"match or standard":    bluge.NewMatchQuery("a zzz").SetField("properties.mode").SetAnalyzer(analyzer.NewStandardAnalyzer()),
		"match no tokens":      bluge.NewMatchQuery("   ").SetField("properties.mode").SetAnalyzer(analyzer.NewStandardAnalyzer()),
		"match default field":  bluge.NewMatchQuery("eu"),
		"regexp fold prefix":   bluge.NewRegexpQuery(`(?i)eu.*`).SetField("properties.region"),
		"regexp anchored":      bluge.NewRegexpQuery(`^eu.*`).SetField("properties.region"),
		"regexp on numeric":    bluge.NewRegexpQuery(`.*`).SetField("properties.skill"),
		"wildcard escapes":     bluge.NewWildcardQuery("us.*").SetField("properties.region"),
		"wildcard on bool":     bluge.NewWildcardQuery("?").SetField("properties.premium"),
		"regexp empty literal": bluge.NewRegexpQuery(`ranked`).SetField("properties.mode"),
	}

	for name, q := range queries {
		if !assertMatchmakerEvalEquivalent(t, reader, tickets, name, q) {
			t.Errorf("query %q unexpectedly not supported by the evaluator", name)
		}
	}

	// Queries Bluge cannot execute must not be compiled, so the search error path is preserved.
	for name, q := range map[string]bluge.Query{
		"invalid regexp":    bluge.NewRegexpQuery(`(`).SetField("properties.region"),
		"word boundary":     bluge.NewRegexpQuery(`\beu`).SetField("properties.region"),
		"end anchor":        bluge.NewRegexpQuery(`eu$`).SetField("properties.region"),
		"date out of range": bluge.NewDateRangeInclusiveQuery(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{}, true, true).SetField("properties.since"),
	} {
		_, searchErr := validateMatchSearch(context.Background(), reader, q, tickets[0].index.Ticket)
		if searchErr != nil {
			if compileMatchmakerQueryMatcher(q) != nil {
				t.Errorf("query %q fails in Bluge (%v) but was compiled by the evaluator", name, searchErr)
			}
			continue
		}
		assertMatchmakerEvalEquivalent(t, reader, tickets, name, q)
	}

	// Query types the evaluator does not support fall back to the index search.
	for name, q := range map[string]bluge.Query{
		"phrase":        bluge.NewMatchPhraseQuery("a b").SetField("properties.mode"),
		"fuzzy":         bluge.NewFuzzyQuery("ranked").SetField("properties.mode"),
		"fuzzy match":   bluge.NewMatchQuery("ranked").SetField("properties.mode").SetFuzziness(1),
		"prefix":        bluge.NewPrefixQuery("rank").SetField("properties.mode"),
		"nested phrase": bluge.NewBooleanQuery().AddMust(term("properties.mode", "ranked")).AddShould(bluge.NewMatchPhraseQuery("a b")),
	} {
		if compileMatchmakerQueryMatcher(q) != nil {
			t.Errorf("query %q unexpectedly supported by the evaluator", name)
		}
	}
}

// TestMatchmakerValidateMatchFallback checks that validateMatch uses the index search when either side has no
// evaluator state, and that results are cached either way.
func TestMatchmakerValidateMatchFallback(t *testing.T) {
	reader, tickets := matchmakerEvalTestIndex(t, []*MatchmakerIndex{
		{Ticket: "a", Properties: map[string]any{"mode": "a b"}, MinCount: 2, MaxCount: 2},
		{Ticket: "b", Properties: map[string]any{"mode": "ranked"}, MinCount: 2, MaxCount: 2},
	})

	phrase, err := ParseQueryString(`+properties.mode:"a b"`)
	if err != nil {
		t.Fatal(err)
	}
	from := &MatchmakerIndex{Ticket: "from", ParsedQuery: phrase, queryMatcher: compileMatchmakerQueryMatcher(phrase)}
	if from.queryMatcher != nil {
		t.Fatal("expected phrase query to be unsupported by the evaluator")
	}

	revCache := &MapOf[string, map[string]bool]{}
	revCache.Store(from.Ticket, map[string]bool{})
	for _, ticket := range tickets {
		ticket.index.evalDoc = ticket.doc
		expected, err := validateMatchSearch(context.Background(), reader, phrase, ticket.index.Ticket)
		if err != nil {
			t.Fatal(err)
		}
		valid, err := validateMatch(context.Background(), revCache, reader, from, ticket.index)
		if err != nil {
			t.Fatal(err)
		}
		if valid != expected {
			t.Fatalf("ticket %s: expected %v, got %v", ticket.index.Ticket, expected, valid)
		}
	}
	cache, _ := revCache.Load(from.Ticket)
	if _, ok := cache["a"]; !ok || len(cache) != 2 {
		t.Fatalf("unexpected cache contents: %v", cache)
	}

	// Supported query, but the target has no eval document.
	term, err := ParseQueryString("+properties.mode:ranked")
	if err != nil {
		t.Fatal(err)
	}
	from = &MatchmakerIndex{Ticket: "from2", ParsedQuery: term, queryMatcher: compileMatchmakerQueryMatcher(term)}
	revCache.Store(from.Ticket, map[string]bool{})
	valid, err := validateMatch(context.Background(), revCache, reader, from, &MatchmakerIndex{Ticket: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if !valid {
		t.Fatal("expected fallback search to match ticket b")
	}
}

// BenchmarkMatchmakerValidateMatchCold compares one uncached reverse validation done with an `_id` constrained index
// search against the single-document evaluator, on an index holding poolSize tickets.
func BenchmarkMatchmakerValidateMatchCold(b *testing.B) {
	for _, poolSize := range []int{100, 1000, 10000} {
		pool := benchmarkRevTickets(poolSize, 7)
		writer, err := bluge.OpenWriter(BlugeInMemoryConfig())
		if err != nil {
			b.Fatal(err)
		}
		indexes := make([]*MatchmakerIndex, 0, poolSize)
		batch := bluge.NewBatch()
		for i, t := range pool {
			properties := make(map[string]any, len(t.strings)+len(t.numbers))
			for k, v := range t.strings {
				properties[k] = v
			}
			for k, v := range t.numbers {
				properties[k] = v
			}
			parsed, err := ParseQueryString(t.query)
			if err != nil {
				b.Fatal(err)
			}
			index := &MatchmakerIndex{Ticket: fmt.Sprintf("ticket%d", i), Properties: properties, MinCount: 2, MaxCount: 2, ParsedQuery: parsed}
			doc, err := MapMatchmakerIndex(index.Ticket, index)
			if err != nil {
				b.Fatal(err)
			}
			index.queryMatcher = compileMatchmakerQueryMatcher(parsed)
			index.evalDoc = newMatchmakerEvalDoc(doc)
			batch.Insert(doc)
			indexes = append(indexes, index)
		}
		if err := writer.Batch(batch); err != nil {
			b.Fatal(err)
		}
		reader, err := writer.Reader()
		if err != nil {
			b.Fatal(err)
		}

		pairs := make([][2]*MatchmakerIndex, 1024)
		rng := rand.New(rand.NewSource(3))
		for i := range pairs {
			pairs[i] = [2]*MatchmakerIndex{indexes[rng.Intn(poolSize)], indexes[rng.Intn(poolSize)]}
		}

		b.Run(fmt.Sprintf("pool=%d/search", poolSize), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				p := pairs[i%len(pairs)]
				if _, err := validateMatchSearch(context.Background(), reader, p[0].ParsedQuery, p[1].Ticket); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("pool=%d/eval", poolSize), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				p := pairs[i%len(pairs)]
				_ = p[0].queryMatcher(p[1].evalDoc)
			}
		})

		_ = reader.Close()
		_ = writer.Close()
	}
}
