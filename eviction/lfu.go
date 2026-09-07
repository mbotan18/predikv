package eviction

// LFU (Least Frequently Used) is a second baseline, added purely so the
// Milestone 6 benchmark can compare three policies rather than two. It evicts
// the key that has been accessed the FEWEST times, on the theory that
// rarely-used keys are the least valuable to keep. Where LRU asks "who was used
// longest ago?", LFU asks "who was used least often?".
//
// FAIRNESS NOTE (a deliberate design choice, documented so the benchmark stays
// credible): textbook LFU has two well-known problems that this simple version
// mitigates so the comparison against LRU/Markov is apples-to-apples:
//
//  1. Ties. Many keys can share the same low frequency (e.g. everything just
//     inserted has count 1). We break ties by recency — evict the
//     least-recently-used among the least-frequently-used — so LFU doesn't
//     degenerate into arbitrary choices.
//
//  2. Newcomer eviction. A freshly inserted key has frequency 1, so pure LFU
//     may evict it immediately if every other key is hotter — meaning new keys
//     can never get established. Both LRU and the Markov policy inherently never
//     evict the key just touched, so to keep the field level we give LFU the
//     same guard: the most-recently-used key is never a victim.
//
// We do NOT implement frequency aging (decaying old counts). Real production
// LFU needs it to avoid "cache pollution" by keys that were hot long ago but
// have gone cold; leaving it out keeps this a simple, explainable baseline and
// is itself a good interview talking point about LFU's limitations.
type LFU struct {
	// No mutex: like the other policies, LFU is only used while the store holds
	// its lock.

	count    map[string]int   // key -> number of times accessed while cached
	lastUsed map[string]int64 // key -> logical time of its most recent access
	clock    int64            // monotonically increasing access counter
}

// NewLFU returns an empty LFU policy.
func NewLFU() *LFU {
	return &LFU{
		count:    make(map[string]int),
		lastUsed: make(map[string]int64),
	}
}

// OnAccess bumps the key's frequency and stamps its recency.
func (p *LFU) OnAccess(key string) {
	p.count[key]++
	p.clock++
	p.lastUsed[key] = p.clock
}

// Remove forgets a key entirely — including its frequency — when it leaves the
// store. So a re-inserted key starts counting from 1 again, which is standard
// LFU behaviour (an evicted key's history is gone).
func (p *LFU) Remove(key string) {
	delete(p.count, key)
	delete(p.lastUsed, key)
}

// SelectVictim returns the least-frequently-used key (ties broken by
// least-recently-used), skipping the single most-recently-used key. Pure query;
// the store calls Remove afterwards. O(n) over the tracked keys.
func (p *LFU) SelectVictim() (string, bool) {
	n := len(p.count)
	if n == 0 {
		return "", false
	}
	if n == 1 {
		for k := range p.count {
			return k, true
		}
	}

	// Find the most-recently-used key first, so we can exclude it (the newcomer
	// / just-touched guard). Ticks are unique, so this is a single key.
	var mruKey string
	var maxT int64 = -1
	for k, t := range p.lastUsed {
		if t > maxT {
			maxT, mruKey = t, k
		}
	}

	// Scan for the victim: lowest count, then lowest lastUsed (LRU tie-break),
	// then lowest key name for full determinism.
	var victim string
	var bestCount int
	var bestLast int64
	found := false
	for k, c := range p.count {
		if k == mruKey {
			continue // never evict the most-recently-used key
		}
		last := p.lastUsed[k]
		if !found ||
			c < bestCount ||
			(c == bestCount && last < bestLast) ||
			(c == bestCount && last == bestLast && k < victim) {
			victim, bestCount, bestLast, found = k, c, last, true
		}
	}
	return victim, true
}
