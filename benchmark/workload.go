package main

import (
	"fmt"
	"math/rand"
)

// A Workload is a synthetic access trace plus metadata the harness needs to
// pick sensible cache capacities.
type Workload struct {
	Name       string   // human-readable name for the results table
	Trace      []string // the ordered sequence of key accesses to replay
	WorkingSet int      // number of DISTINCT keys (so capacity can be set as a %)
}

// keyName turns a key index into a stable string key (e.g. 42 -> "k42").
func keyName(i int) string { return fmt.Sprintf("k%d", i) }

// SequentialWorkload models session-like behaviour: the key space is cut into
// short chains (k0->k1->k2..., then k5->k6->k7..., etc.) and the trace walks the
// chains in a fixed rotation, pass after pass — like users repeatedly stepping
// through known sequences of pages/records. `noise` occasionally substitutes a
// uniformly random key so the pattern is realistic rather than perfectly clean.
//
// WHY THE MARKOV POLICY BEATS LRU HERE. Walking the chains in rotation makes the
// whole trace one long repeating loop over the working set — and a repeating
// loop is the classic case where LRU is PESSIMAL: when the working set is larger
// than the cache, the key about to be needed next is the one accessed longest
// ago (a full lap back), which is exactly the victim LRU throws away. So LRU can
// miss on nearly every access. The Markov policy has learned the loop order, so
// its forward lookahead keeps the RUN of keys about to be needed resident,
// converting those misses into hits.
//
// The size of the win depends on how far ahead the policy can see (its horizon)
// versus how big the gap between working set and cache is: when the cache is
// close enough to the working set that the horizon can bridge the gap, Markov
// wins big; under extreme pressure (cache far below the working set) even the
// lookahead cannot cover the gap and it falls back toward LRU. That capacity
// dependence is the honest, expected behaviour.
func SequentialWorkload(workingSet, chainLen, accesses int, noise float64, seed int64) Workload {
	r := rand.New(rand.NewSource(seed))
	numChains := workingSet / chainLen
	if numChains < 1 {
		numChains = 1
	}

	trace := make([]string, 0, accesses)
	chain := 0
	for len(trace) < accesses {
		base := chain * chainLen
		for offset := 0; offset < chainLen && len(trace) < accesses; offset++ {
			if r.Float64() < noise {
				trace = append(trace, keyName(r.Intn(workingSet)))
				continue
			}
			trace = append(trace, keyName(base+offset))
		}
		chain = (chain + 1) % numChains
	}
	return Workload{Name: "sequential", Trace: trace, WorkingSet: workingSet}
}

// UniformWorkload is i.i.d. uniform random access: every access is an
// independent uniformly random key. There is NO sequential structure, so the
// Markov model has nothing to learn — this is the deliberate "adversarial"
// case where we expect the predictor to do no better than LRU (and perhaps
// marginally worse, from the prediction overhead). Including it is what keeps
// the benchmark honest rather than cherry-picked.
func UniformWorkload(workingSet, accesses int, seed int64) Workload {
	r := rand.New(rand.NewSource(seed))
	trace := make([]string, accesses)
	for i := range trace {
		trace[i] = keyName(r.Intn(workingSet))
	}
	return Workload{Name: "uniform", Trace: trace, WorkingSet: workingSet}
}

// ZipfianWorkload models the realistic "a few keys are very hot, most are cold"
// pattern (web traffic, popular products, etc.). Access frequency follows a
// Zipf distribution. There is still no SEQUENTIAL correlation between
// consecutive accesses — just a skew in how often each key appears — so we
// expect LFU (which tracks frequency) to look strong here, LRU decent, and
// Markov roughly on par (its sequential edge doesn't apply to pure frequency
// skew). Another honesty check.
func ZipfianWorkload(workingSet, accesses int, s float64, seed int64) Workload {
	r := rand.New(rand.NewSource(seed))
	// rand.NewZipf draws from a Zipf distribution over [0, imax]. s>1 controls
	// skew (larger = more skewed toward key 0); v shifts the distribution. It
	// returns values in [0, imax], so imax = workingSet-1 covers every key.
	z := rand.NewZipf(r, s, 1.0, uint64(workingSet-1))
	trace := make([]string, accesses)
	for i := range trace {
		trace[i] = keyName(int(z.Uint64()))
	}
	return Workload{Name: "zipfian", Trace: trace, WorkingSet: workingSet}
}
