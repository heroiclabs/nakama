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
	"math/rand"
	"testing"

	"github.com/gofrs/uuid/v5"
)

// benchmarkRevTicket describes a ticket with an asymmetric, skill-window based query, so that
// reverse (mutual) validation has real work to do and frequently rejects candidates.
type benchmarkRevTicket struct {
	query   string
	strings map[string]string
	numbers map[string]float64
}

func benchmarkRevTickets(n int, seed int64) []benchmarkRevTicket {
	rng := rand.New(rand.NewSource(seed))
	modes := []string{"ranked", "casual"}
	regions := []string{"eu", "us", "asia"}
	tickets := make([]benchmarkRevTicket, n)
	for i := range tickets {
		mode := modes[rng.Intn(len(modes))]
		region := regions[rng.Intn(len(regions))]
		skill := float64(1000 + rng.Intn(1000))
		window := float64(100 + rng.Intn(200))
		query := fmt.Sprintf("+properties.mode:%s +properties.region:%s +properties.skill:>=%v +properties.skill:<=%v",
			mode, region, skill-window, skill+window)
		switch i % 5 {
		case 0:
			// Optional preference, does not affect matching but adds a should clause.
			query += " properties.region:eu"
		case 1:
			// Exclusion clause.
			query += fmt.Sprintf(" -properties.blocked:b%d", rng.Intn(50))
		case 2:
			// Wildcard clause.
			query += " +properties.platform:p*"
		}
		tickets[i] = benchmarkRevTicket{
			query: query,
			strings: map[string]string{
				"mode":     mode,
				"region":   region,
				"platform": "pc",
				"blocked":  fmt.Sprintf("b%d", rng.Intn(50)),
			},
			numbers: map[string]float64{
				"skill": skill,
			},
		}
	}
	return tickets
}

// BenchmarkMatchmakerRevPrecisionCold measures full matchmaker process passes with rev_precision enabled,
// where every pass starts with a fresh pool and therefore a cold reverse-validation cache.
func BenchmarkMatchmakerRevPrecisionCold(b *testing.B) {
	for _, poolSize := range []int{250, 1000} {
		for _, counts := range [][2]int{{2, 2}, {4, 8}} {
			b.Run(fmt.Sprintf("pool=%d/min=%d/max=%d", poolSize, counts[0], counts[1]), func(b *testing.B) {
				benchmarkMatchmakerRevPrecisionCold(b, poolSize, counts[0], counts[1])
			})
		}
	}
}

func benchmarkMatchmakerRevPrecisionCold(b *testing.B, poolSize, minCount, maxCount int) {
	matchMaker, cleanup, err := createTestMatchmaker(b, loggerForBenchmark(b), false, nil)
	if err != nil {
		b.Fatalf("error creating test matchmaker: %v", err)
	}
	defer cleanup()
	if !matchMaker.config.GetMatchmaker().RevPrecision {
		b.Fatal("expected rev precision to be enabled")
	}

	pool := benchmarkRevTickets(poolSize, 42)

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		added := make([]string, 0, poolSize)
		for _, t := range pool {
			sessionID, _ := uuid.NewV4()
			ticket, _, err := matchMaker.Add(context.Background(), []*MatchmakerPresence{
				{
					UserId:    sessionID.String(),
					SessionId: sessionID.String(),
					Username:  sessionID.String(),
					Node:      "0",
					SessionID: sessionID,
				},
			}, sessionID.String(), "", t.query, minCount, maxCount, 1, t.strings, t.numbers)
			if err != nil {
				b.Fatalf("error matchmaker add: %v", err)
			}
			added = append(added, ticket)
		}
		b.StartTimer()

		matchMaker.Process()

		b.StopTimer()
		// Drop whatever is left so the next pass starts cold.
		matchMaker.Remove(added)
		b.StartTimer()
	}
}

// BenchmarkMatchmakerAdd measures the cost of adding one ticket, which includes indexing it.
func BenchmarkMatchmakerAdd(b *testing.B) {
	matchMaker, cleanup, err := createTestMatchmaker(b, loggerForBenchmark(b), false, nil)
	if err != nil {
		b.Fatalf("error creating test matchmaker: %v", err)
	}
	defer cleanup()

	pool := benchmarkRevTickets(1000, 42)
	added := make([]string, 0, len(pool))

	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		t := pool[n%len(pool)]
		sessionID, _ := uuid.NewV4()
		ticket, _, err := matchMaker.Add(context.Background(), []*MatchmakerPresence{
			{
				UserId:    sessionID.String(),
				SessionId: sessionID.String(),
				Username:  sessionID.String(),
				Node:      "0",
				SessionID: sessionID,
			},
		}, sessionID.String(), "", t.query, 2, 2, 1, t.strings, t.numbers)
		if err != nil {
			b.Fatalf("error matchmaker add: %v", err)
		}
		added = append(added, ticket)
		if len(added) == len(pool) {
			b.StopTimer()
			matchMaker.Remove(added)
			added = added[:0]
			b.StartTimer()
		}
	}
}
