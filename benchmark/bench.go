// Command bench runs predikv's eviction policies against several synthetic
// workloads at several cache capacities, and prints a hit-rate / latency table.
//
// Run it with:
//
//	go run ./benchmark              # table to stdout
//	go run ./benchmark -csv         # CSV instead (for plotting elsewhere)
//	go run ./benchmark -keys 500 -n 200000 -seed 7
//
// (We run the whole package, not a single file, because bench.go and
// workload.go are one package.)
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"predikv/eviction"
	"predikv/store"
)

// policyFactory builds a fresh policy. We need a factory (not a single policy
// instance) because every (workload, capacity, policy) run must start from a
// clean slate — a policy carries learned state that must not leak between runs.
type policyFactory struct {
	name string
	make func() eviction.EvictionPolicy
}

var policies = []policyFactory{
	{"lru", func() eviction.EvictionPolicy { return eviction.NewLRU() }},
	{"lfu", func() eviction.EvictionPolicy { return eviction.NewLFU() }},
	{"markov", func() eviction.EvictionPolicy { return eviction.NewMarkovPolicy() }},
}

// result is one row of the output table.
type result struct {
	workload string
	capPct   int
	capacity int
	policy   string
	hitRate  float64
	avgLat   time.Duration
}

func main() {
	keys := flag.Int("keys", 120, "working-set size (number of distinct keys)")
	n := flag.Int("n", 50_000, "number of accesses per workload trace")
	seed := flag.Int64("seed", 1, "RNG seed (fixed for reproducibility)")
	csv := flag.Bool("csv", false, "emit CSV instead of a formatted table")
	chainLen := flag.Int("chainlen", 6, "sequential: keys per chain")
	noise := flag.Float64("noise", 0.05, "sequential: fraction of random-key noise")
	flag.Parse()

	// Generate each workload trace ONCE, so every policy/capacity is measured on
	// the identical sequence — a fair, apples-to-apples comparison.
	workloads := []Workload{
		SequentialWorkload(*keys, *chainLen, *n, *noise, *seed),
		UniformWorkload(*keys, *n, *seed),
		ZipfianWorkload(*keys, *n, 1.2, *seed), // s=1.2: moderately skewed
	}

	// Capacities as a percentage of the working set. We span from heavy pressure
	// (10%) to a roomy cache (90%). The wide span matters for the sequential
	// workload: a repeating loop is LRU's worst case at EVERY capacity below
	// 100%, but the predictive policy can only reach its near-optimal hit rate
	// once the cache is large enough to hold the run of keys it predicts — so
	// its advantage grows with capacity, which the 90% point makes visible.
	capPcts := []int{10, 50, 90}

	var results []result
	for _, w := range workloads {
		for _, pct := range capPcts {
			capacity := w.WorkingSet * pct / 100
			if capacity < 1 {
				capacity = 1
			}
			for _, pf := range policies {
				hit, lat := replay(w.Trace, capacity, pf.make())
				results = append(results, result{
					workload: w.Name, capPct: pct, capacity: capacity,
					policy: pf.name, hitRate: hit, avgLat: lat,
				})
			}
		}
	}

	if *csv {
		printCSV(results)
	} else {
		printTable(results, *keys, *n, *seed)
	}
}

// replay drives one policy through one trace at one capacity and returns the
// cache hit rate and the average per-access latency.
//
// It models a read-through cache: for each access we GET the key; a hit is an
// access that was already cached, and on a miss we SET it (simulating fetching
// from a backing store), which is what triggers eviction under memory pressure.
// Both GET-hits and SET-on-miss feed the policy exactly one access, so the
// Markov model sees the true trace order.
func replay(trace []string, capacity int, policy eviction.EvictionPolicy) (hitRate float64, avgLatency time.Duration) {
	st := store.New(capacity, policy)

	// Time the whole loop and divide, rather than calling time.Now() per access
	// (whose overhead would swamp a sub-microsecond operation). This average
	// therefore includes the policy's eviction cost — which is the interesting
	// difference (Markov's O(n) SelectVictim vs LRU's O(1)).
	hits := 0
	start := time.Now()
	for _, k := range trace {
		if _, ok := st.Get(k); ok {
			hits++
		} else {
			st.Set(k, k) // value is irrelevant to hit-rate; reuse the key
		}
	}
	elapsed := time.Since(start)

	n := len(trace)
	return float64(hits) / float64(n), elapsed / time.Duration(n)
}

// --- output ---

func printTable(results []result, keys, n int, seed int64) {
	fmt.Printf("predikv benchmark  (working set = %d keys, %d accesses, seed = %d)\n", keys, n, seed)
	fmt.Println("hit rate = fraction of accesses already cached; latency = avg per access")
	fmt.Println()

	// Group rows by workload, then capacity, keeping policy order stable.
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].workload != results[j].workload {
			return results[i].workload < results[j].workload
		}
		if results[i].capPct != results[j].capPct {
			return results[i].capPct < results[j].capPct
		}
		return policyRank(results[i].policy) < policyRank(results[j].policy)
	})

	fmt.Printf("%-11s %-14s %-8s %-9s %-12s %s\n", "workload", "capacity", "policy", "hit rate", "avg latency", "hit-rate bar")
	fmt.Println("-------------------------------------------------------------------------------")
	var lastWL string
	var lastCap int
	for _, r := range results {
		wl := r.workload
		if wl == lastWL {
			wl = "" // blank repeats for readability
		} else {
			lastWL = r.workload
			lastCap = -1
		}
		capCol := ""
		if r.capPct != lastCap {
			capCol = fmt.Sprintf("%d%% (%d)", r.capPct, r.capacity)
			lastCap = r.capPct
		}
		fmt.Printf("%-11s %-14s %-8s %7.2f%%  %-12s %s\n",
			wl, capCol, r.policy, r.hitRate*100, r.avgLat.String(), bar(r.hitRate))
	}
	fmt.Println()
	fmt.Println("Reading it: on 'sequential' (a repeating loop, LRU's worst case) markov")
	fmt.Println("beats LRU by a wide margin, the more so the roomier the cache; LFU also")
	fmt.Println("does well there via frequency lock-in. On 'uniform' there is no structure")
	fmt.Println("to learn, so markov exactly matches LRU. On 'zipfian' (pure frequency")
	fmt.Println("skew, no order) LFU leads and markov tracks LRU. markov's latency is")
	fmt.Println("higher: its lookahead does real work LRU/LFU do not.")
}

// bar draws a tiny ASCII bar (0..20 blocks) so hit rates are scannable at a
// glance — the "simple text chart" the spec allows.
func bar(frac float64) string {
	const width = 20
	blocks := int(frac*float64(width) + 0.5)
	out := make([]byte, width)
	for i := range out {
		if i < blocks {
			out[i] = '#'
		} else {
			out[i] = '.'
		}
	}
	return string(out)
}

func printCSV(results []result) {
	w := os.Stdout
	fmt.Fprintln(w, "workload,capacity_pct,capacity_keys,policy,hit_rate,avg_latency_ns")
	for _, r := range results {
		fmt.Fprintf(w, "%s,%d,%d,%s,%.4f,%d\n",
			r.workload, r.capPct, r.capacity, r.policy, r.hitRate, r.avgLat.Nanoseconds())
	}
}

// policyRank keeps policies in a fixed, meaningful order in the table.
func policyRank(name string) int {
	switch name {
	case "lru":
		return 0
	case "lfu":
		return 1
	case "markov":
		return 2
	}
	return 3
}
