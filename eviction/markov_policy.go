package eviction

import "math"

// recencyWeight (beta) is how much the recency signal counts RELATIVE to the
// prediction signal in the eviction score. Prediction is the primary driver
// (that is the whole point of the policy), so recency gets a small weight: it
// only decides between keys the model is equally (un)sure about. beta = 0.25
// lets a confidently predicted key clearly outrank an unpredicted one, while
// still ordering unpredicted keys by recency. It is a tunable knob, documented
// in the README so the policy stays explainable rather than a black box.
const recencyWeight = 0.25

// horizon and pathDecay control the forward LOOKAHEAD (see futureScores). A
// single-step predictor can only ever protect the one immediately-next key, so
// as soon as more than one upcoming key is missing it collapses to LRU. Walking
// the most-likely predicted path `horizon` steps ahead lets the policy protect
// the whole RUN of keys about to be needed, which is what actually beats LRU on
// looping/sequential access. pathDecay (<1) weights nearer keys more, so under
// pressure the SOONEST-needed keys are the ones retained.
const (
	horizon   = 96
	pathDecay = 0.9
	// minConfidence gates the lookahead: we only follow a predicted step when
	// the model puts at least this probability on it. A genuine sequential
	// successor scores high (a well-trained chain approaches ~0.9), whereas mere
	// frequency skew (a "hot" key under a Zipfian workload sits around ~0.3) or
	// uniform noise (~1/V) fall below the bar. So this both (a) keeps the walk
	// honest — it only chases continuations the model is actually confident about
	// — and (b) stops it running the full horizon on every eviction for
	// unstructured workloads, which would be far too slow.
	minConfidence = 0.4
)

// MarkovPolicy is the predictive eviction policy. It keeps the LRU recency
// signal AND a second-order Markov model of the access sequence, and evicts the
// key with the lowest combined score.
//
// SCORING FORMULA (documented precisely in the README too):
//
//	score(key) = future(key) + beta * recency(key)
//
//	future(key)  >= 0 -- the PRIMARY signal: how soon the model expects this key
//	                     to be accessed. Computed by walking the most-likely
//	                     predicted path `horizon` steps forward from the current
//	                     context; a key first predicted at step s scores
//	                     pathDecay^s (nearer = higher), or 0 if it is not on the
//	                     predicted path at all. See futureScores.
//	recency(key) in [0,1] -- normalized recency of the key's last access among
//	                     currently cached keys (0 = oldest, 1 = newest). The
//	                     retained LRU signal, used as a secondary term.
//	beta          >= 0 -- weight of recency vs prediction (default 0.25).
//
// The victim is the lowest-scoring key, so we "prefer evicting keys with low
// predicted-future-access probability" (the spec's wording): keys NOT on the
// predicted path score only beta*recency and are evicted first, keeping the run
// of keys the model expects to need next — even when they are the ones plain
// LRU would have thrown away. That is precisely how the policy beats LRU on
// sequential patterns.
//
// WHY KEEP RECENCY AT ALL (rather than predict-only): on cold start, and for
// any context the model has never seen, the lookahead stops immediately and
// future(key) is 0 for everyone. The recency term then decides — so the policy
// degrades gracefully to plain LRU exactly when prediction has nothing useful
// to say. A pure predictor would instead evict essentially at random there.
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

	beta float64 // recency weight
}

// NewMarkovPolicy returns a ready policy with a fresh model and default weight.
func NewMarkovPolicy() *MarkovPolicy {
	return &MarkovPolicy{
		model:      NewMarkov(),
		lastAccess: make(map[string]int64),
		beta:       recencyWeight,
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

// futureScores walks the most-likely predicted path forward from the current
// context, up to `horizon` steps, and returns a "how soon will this be needed"
// weight per key on that path: a key first reached at step s scores
// pathDecay^s (so the very next key scores ~1 and further-off keys taper).
//
// At each step we take the single top-ranked prediction as the assumed next
// access and advance the context — a greedy walk down the chain the model has
// learned. We STOP as soon as we hit a context the model has not seen (Known ==
// false), because from there the prediction would be a meaningless uniform
// guess; that is also what makes the whole thing collapse cleanly to LRU on
// cold start (the very first context is unknown, so the map comes back empty).
// Recording only the FIRST time a key appears keeps the nearest (largest)
// weight for keys that recur within the horizon.
func (p *MarkovPolicy) futureScores() map[string]float64 {
	scores := make(map[string]float64)
	prev2, prev1 := p.model.Context()
	weight := 1.0
	for step := 0; step < horizon; step++ {
		next, prob, ok := p.model.PredictTop(prev2, prev1)
		if !ok || prob < minConfidence {
			break // unseen or not-confident-enough context: stop the walk
		}
		if _, seen := scores[next]; !seen {
			scores[next] = weight
		}
		weight *= pathDecay
		prev2, prev1 = prev1, next
	}
	return scores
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

	// Compute the forward-looking "future access" score for the run of keys the
	// model expects to be needed next (see futureScores). O(1) lookup per key.
	future := p.futureScores()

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
		// Prediction is primary; recency is the weighted secondary term.
		score := future[k] + p.beta*recency // future[k] is 0 if not on the path
		// Lowest score wins; ties broken by smaller key name for determinism.
		if score < best || (score == best && k < victim) {
			best = score
			victim = k
		}
	}
	return victim, true
}
