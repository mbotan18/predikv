package eviction

import "math"

// defaultAlpha is how strongly a Markov prediction can override recency in the
// eviction score. With alpha = 2, a predicted-next key with probability 0.5
// gets a +1.0 boost — enough to lift even the oldest key (recency 0) above a
// mid-recency, unpredicted one, which is exactly the "rescue the key we're
// about to need" behaviour we want. It is a tunable knob; the value is
// documented in the README so the policy stays explainable, not a black box.
const defaultAlpha = 2.0

// MarkovPolicy is the predictive eviction policy. It keeps the LRU recency
// signal AND a second-order Markov model of the access sequence, and evicts the
// key with the lowest combined score.
//
// SCORING FORMULA (documented precisely in the README too):
//
//	score(key) = recency(key) + alpha * P(key | last-two-keys)
//
//	recency(key) in [0,1]  -- normalized recency of the key's last access among
//	                          currently cached keys (0 = oldest, 1 = newest).
//	                          This is the preserved LRU signal.
//	P(key | ctx)  in [0,1) -- the Markov model's smoothed probability that this
//	                          key is the NEXT access, given the last two keys
//	                          (0 if the model doesn't list it). The predictive
//	                          boost.
//	alpha          >= 0     -- weight of prediction vs recency (default 2.0).
//
// The victim is the lowest-scoring key. We KEEP the recency term (rather than
// scoring on prediction alone) because a pure predictor is blind on cold start
// and to novel keys the model has never seen — it would assign them all the
// same tiny probability and evict essentially at random. Recency is the safety
// net; prediction only re-ranks on top of it.
type MarkovPolicy struct {
	// No mutex: like the LRU tracker, this policy is only ever called while the
	// store holds its lock.

	model *Markov // second-order transition model (Milestone 4)

	// lastAccess maps each currently tracked key to the logical time of its most
	// recent access. clock is a monotonically increasing counter bumped on every
	// access, so larger lastAccess == more recently used. Using a counter (not
	// wall-clock time) makes recency ordering exact and test-reproducible.
	lastAccess map[string]int64
	clock      int64

	alpha float64
}

// NewMarkovPolicy returns a ready policy with a fresh model and default alpha.
func NewMarkovPolicy() *MarkovPolicy {
	return &MarkovPolicy{
		model:      NewMarkov(),
		lastAccess: make(map[string]int64),
		alpha:      defaultAlpha,
	}
}

// Model exposes the underlying transition model (used by the benchmark harness
// in Milestone 6, and by tests). The policy owns it; callers should treat it as
// read-mostly.
func (p *MarkovPolicy) Model() *Markov { return p.model }

// OnAccess folds one access into both signals: it trains the Markov model
// (which also advances the model's two-key context) and stamps the key's
// recency.
func (p *MarkovPolicy) OnAccess(key string) {
	p.model.Observe(key) // updates transition counts AND the current context
	p.clock++
	p.lastAccess[key] = p.clock
}

// Remove forgets a key's recency when it leaves the store. It deliberately does
// NOT touch the model: evicting a value does not mean we should unlearn the
// access PATTERN that key participated in — that history is still useful for
// predicting the keys that remain.
func (p *MarkovPolicy) Remove(key string) {
	delete(p.lastAccess, key)
}

// SelectVictim scores every currently tracked key and returns the lowest — the
// least valuable to keep. It never removes anything (pure query; the store
// calls Remove afterwards).
func (p *MarkovPolicy) SelectVictim() (string, bool) {
	n := len(p.lastAccess)
	if n == 0 {
		return "", false
	}
	if n == 1 {
		// Only one key: it is the victim by default.
		for k := range p.lastAccess {
			return k, true
		}
	}

	// First pass: find the recency range for normalization and identify the
	// most-recently-used key (the one with the largest clock value), which we
	// will NEVER evict — evicting the key that was just touched would be absurd
	// and breaks the LRU guarantee we are building on. Because each access gets
	// a unique clock tick, every key's lastAccess is distinct, so maxT is a
	// single well-defined key.
	var minT, maxT int64
	var mruKey string
	first := true
	for k, t := range p.lastAccess {
		if first {
			minT, maxT, mruKey, first = t, t, k, false
			continue
		}
		if t < minT {
			minT = t
		}
		if t > maxT {
			maxT, mruKey = t, k
		}
	}

	// Look up the model's prediction for the current context once, into a map
	// for O(1) per-key lookup.
	prev2, prev1 := p.model.Context()
	predOf := make(map[string]float64)
	for _, sk := range p.model.Predict(prev2, prev1) {
		predOf[sk.Key] = sk.Score
	}

	// span > 0 because n >= 2 and clock ticks are unique, so no divide-by-zero.
	span := float64(maxT - minT)

	// Second pass: score every candidate except the MRU key; keep the lowest.
	var victim string
	best := math.Inf(1)
	for k, t := range p.lastAccess {
		if k == mruKey {
			continue // most-recently-used key is never evicted
		}
		recency := float64(t-minT) / span
		score := recency + p.alpha*predOf[k] // predOf[k] is 0 if not predicted
		// Lowest score wins; ties broken by smaller key name for determinism.
		if score < best || (score == best && k < victim) {
			best = score
			victim = k
		}
	}
	return victim, true
}
