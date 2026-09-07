package main

import (
	"strconv"
	"strings"
	"testing"
)

// parseKey turns "k42" back into 42 for structural assertions.
func parseKey(t *testing.T, k string) int {
	t.Helper()
	i, err := strconv.Atoi(strings.TrimPrefix(k, "k"))
	if err != nil {
		t.Fatalf("bad key %q: %v", k, err)
	}
	return i
}

// distinct counts the number of unique keys in a trace.
func distinct(trace []string) int {
	set := map[string]struct{}{}
	for _, k := range trace {
		set[k] = struct{}{}
	}
	return len(set)
}

// TestDeterministicWithSeed: the same seed must reproduce the same trace, so
// benchmark runs are repeatable.
func TestDeterministicWithSeed(t *testing.T) {
	a := UniformWorkload(50, 1000, 99)
	b := UniformWorkload(50, 1000, 99)
	if len(a.Trace) != len(b.Trace) {
		t.Fatalf("lengths differ: %d vs %d", len(a.Trace), len(b.Trace))
	}
	for i := range a.Trace {
		if a.Trace[i] != b.Trace[i] {
			t.Fatalf("trace diverges at %d: %q vs %q", i, a.Trace[i], b.Trace[i])
		}
	}
}

// TestWorkingSetBounds: every key stays within [k0, k{workingSet-1}] and the
// trace has the requested length, for all three generators.
func TestWorkingSetBounds(t *testing.T) {
	const ws, n = 40, 5000
	for _, w := range []Workload{
		SequentialWorkload(ws, 5, n, 0.1, 1), // chains of 5, 10% noise
		UniformWorkload(ws, n, 1),
		ZipfianWorkload(ws, n, 1.2, 1),
	} {
		if len(w.Trace) != n {
			t.Fatalf("%s: trace len = %d; want %d", w.Name, len(w.Trace), n)
		}
		if w.WorkingSet != ws {
			t.Fatalf("%s: WorkingSet = %d; want %d", w.Name, w.WorkingSet, ws)
		}
		for _, k := range w.Trace {
			idx := parseKey(t, k)
			if idx < 0 || idx >= ws {
				t.Fatalf("%s: key index %d out of range [0,%d)", w.Name, idx, ws)
			}
		}
		if distinct(w.Trace) > ws {
			t.Fatalf("%s: distinct keys %d exceed working set %d", w.Name, distinct(w.Trace), ws)
		}
	}
}

// TestSequentialHasStructure: with no noise, most adjacent accesses should be
// consecutive steps within a chain (index i followed by i+1). This is the
// property the Markov model exploits; without it the sequential benchmark would
// prove nothing.
func TestSequentialHasStructure(t *testing.T) {
	// Zero noise -> pure chain rotation, so structure is maximal.
	w := SequentialWorkload(50, 5, 10000, 0.0, 1) // chains of 5, no noise
	inChain := 0
	for i := 1; i < len(w.Trace); i++ {
		prev := parseKey(t, w.Trace[i-1])
		cur := parseKey(t, w.Trace[i])
		// A within-chain step advances by exactly 1 and does not cross a chain
		// boundary (chains start at multiples of chainLen=5).
		if cur == prev+1 && cur%5 != 0 {
			inChain++
		}
	}
	frac := float64(inChain) / float64(len(w.Trace)-1)
	// chainLen 5 => 4 of every 5 steps are in-chain in the ideal case (~0.8);
	// require a clear majority to confirm real sequential structure.
	if frac < 0.6 {
		t.Fatalf("sequential structure too weak: only %.0f%% in-chain steps", frac*100)
	}
}

// TestZipfianIsSkewed: the hottest key must appear far more often than the
// average key, otherwise it is not really a "some keys are hot" workload.
func TestZipfianIsSkewed(t *testing.T) {
	const ws, n = 100, 50000
	w := ZipfianWorkload(ws, n, 1.2, 1)
	freq := map[string]int{}
	maxFreq := 0
	for _, k := range w.Trace {
		freq[k]++
		if freq[k] > maxFreq {
			maxFreq = freq[k]
		}
	}
	mean := float64(n) / float64(ws)
	if float64(maxFreq) < 3*mean {
		t.Fatalf("zipfian not skewed enough: hottest key freq %d vs mean %.1f", maxFreq, mean)
	}
}
