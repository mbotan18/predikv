package eviction

import (
	"sort"
	"sync"
)

// This file implements the predictive model that makes predikv different from a
// plain LRU cache: a SECOND-ORDER MARKOV CHAIN over the key-access sequence.
//
// THE IDEA (and the dissertation callback):
// A Markov chain models a sequence by assuming the next item depends only on a
// fixed-length window of recent items. Here the "items" are cache keys and the
// sequence is the global access log from Milestone 3. A *second-order* chain
// conditions on the last TWO keys: it learns P(key_t | key_{t-2}, key_{t-1}).
// This is exactly the n-gram transition-matrix modelling used for text
// generation in the dissertation (there the items were words; here they are
// cache keys) — same maths, different domain.
//
// WHY SECOND-ORDER (two keys of context) rather than first-order (one)?
// It is a bias/variance and memory trade-off:
//   - First-order (P(next | last1)) needs little memory (one row per distinct
//     key) but captures less structure: it cannot tell "A then B" apart from
//     "C then B" even if they lead to very different next keys.
//   - Second-order (P(next | last2)) captures more sequential structure — the
//     kind that session-like access patterns (A→B→C) actually have — at the
//     cost of a larger, sparser table (one row per distinct PAIR of keys).
//   - Third-order and beyond keep improving in theory but the table grows
//     roughly with vocab^order and most contexts are seen too rarely to
//     estimate reliably (data sparsity). Second-order is the sweet spot the
//     spec calls for.
// We keep a first-order table too, purely as a BACKOFF when a second-order
// context has never been seen (see Predict).

// ScoredKey is one candidate next-key together with its predicted probability.
type ScoredKey struct {
	Key   string
	Score float64 // smoothed conditional probability P(Key | context)
}

// context is the two-key history a second-order chain conditions on:
// (key_{t-2}, key_{t-1}). It is a struct (not a concatenated string) so keys
// containing any bytes — including separators — can never collide.
type context struct {
	prev2 string
	prev1 string
}

// Markov holds the online-updated transition counts.
type Markov struct {
	// One mutex guards all of the below. The model is both WRITTEN (Observe, as
	// each access arrives) and READ (Predict) and, once wired into the store in
	// Milestone 5, those can happen from different goroutines. A plain Mutex is
	// enough; an RWMutex could let concurrent Predicts run in parallel, but
	// Observe happens on every single access so writes are frequent — the
	// simpler lock is the honest choice here.
	mu sync.Mutex

	// second[(p2,p1)][next] = number of times `next` immediately followed the
	// ordered pair (p2, p1). This is the second-order transition table.
	second map[context]map[string]int

	// first[p1][next] = number of times `next` immediately followed p1. This is
	// the first-order model, used only as a backoff for unseen 2-key contexts.
	first map[string]map[string]int

	// vocab is the set of distinct keys ever observed. Its size V is both the
	// number of possible outcomes for the uniform floor (1/V each) and the
	// add-one smoothing term in the denominator (total + V).
	vocab map[string]struct{}

	// prev1/prev2 form the sliding window used for ONLINE updates: they hold the
	// last one/two keys Observe has seen so the next call knows its context.
	prev1, prev2       string
	hasPrev1, hasPrev2 bool
}

// NewMarkov returns an empty model.
func NewMarkov() *Markov {
	return &Markov{
		second: make(map[context]map[string]int),
		first:  make(map[string]map[string]int),
		vocab:  make(map[string]struct{}),
	}
}

// observe folds one key into the model, assuming the caller holds m.mu. It
// increments the transition counts implied by the current window and then
// slides the window forward. Splitting this out (unlocked) lets both the
// single-key Observe and the bulk Train reuse the exact same counting logic.
func (m *Markov) observe(key string) {
	// Every key seen enters the vocabulary.
	m.vocab[key] = struct{}{}

	if m.hasPrev1 {
		// Record the first-order transition prev1 -> key.
		fm := m.first[m.prev1]
		if fm == nil {
			fm = make(map[string]int)
			m.first[m.prev1] = fm
		}
		fm[key]++

		if m.hasPrev2 {
			// Record the second-order transition (prev2, prev1) -> key.
			ctx := context{prev2: m.prev2, prev1: m.prev1}
			sm := m.second[ctx]
			if sm == nil {
				sm = make(map[string]int)
				m.second[ctx] = sm
			}
			sm[key]++
		}
	}

	// Slide the window: what was prev1 becomes prev2, and key becomes prev1.
	m.prev2, m.hasPrev2 = m.prev1, m.hasPrev1
	m.prev1, m.hasPrev1 = key, true
}

// Observe folds a single new access into the model. This is the ONLINE update
// path — Milestone 5 will call it from the store on every GET/SET so the model
// keeps learning as traffic arrives.
func (m *Markov) Observe(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.observe(key)
}

// Train folds an entire sequence in order. Used to warm the model from history
// and by the unit tests. It leaves the sliding window positioned at the end of
// seq, so a later Observe continues the sequence seamlessly.
func (m *Markov) Train(seq []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range seq {
		m.observe(k)
	}
}

// LearnFrom warms the model in one shot from the last n entries of an access
// log (the Milestone 3 AccessSource). It exists to show the decoupling working
// end to end; the steady-state path is Observe, called per access.
func (m *Markov) LearnFrom(src AccessSource, n int) {
	m.Train(src.Recent(n))
}

// PredictTop returns just the single most-likely next key for the context and
// its smoothed probability. It is a cheaper cousin of Predict used by the
// eviction policy's forward lookahead: it allocates nothing and does no sort,
// just an argmax over the context's counts. ok is false when the context is
// unseen (so there is no confident prediction, only the uniform floor) — the
// lookahead treats that as a signal to stop.
func (m *Markov) PredictTop(prev2, prev1 string) (key string, prob float64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	V := len(m.vocab)
	if V == 0 {
		return "", 0, false
	}
	counts, seen := m.second[context{prev2: prev2, prev1: prev1}]
	if !seen {
		counts, seen = m.first[prev1]
	}
	if !seen {
		return "", 0, false // unseen context -> uniform, i.e. no confident top
	}
	total := 0
	for _, c := range counts {
		total += c
	}
	denom := float64(total + V)
	best, bestProb := "", -1.0
	for k, c := range counts {
		p := float64(c+1) / denom
		if p > bestProb || (p == bestProb && k < best) {
			best, bestProb = k, p
		}
	}
	return best, bestProb, true
}

// Context returns the current sliding window — the last two keys observed —
// which is the context the NEXT access will be predicted from. Before two keys
// have been seen the missing slots are empty strings (an unseen context, which
// Predict handles by backing off). The Markov eviction policy uses this so it
// doesn't have to track the window a second time.
func (m *Markov) Context() (prev2, prev1 string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prev2, m.prev1
}

// Predict returns candidate next-keys for the context (prev2, prev1), ranked by
// smoothed probability, most likely first (ties broken by key name so results
// are deterministic and testable).
//
// THE BACKOFF + SMOOTHING RULE (documented precisely because the acceptance
// criteria pin it down):
//
// Let V = number of distinct keys seen. Given context (prev2, prev1):
//
//  1. SECOND-ORDER: if we have ever seen this exact 2-key context, score its
//     observed candidates with Laplace (add-one) smoothing:
//     P(k | prev2, prev1) = (count(k) + 1) / (total + V)
//
//  2. FIRST-ORDER BACKOFF: else if we have seen prev1 as a 1-key context, apply
//     the same add-one formula to the first-order counts. "Backing off" to a
//     shorter, better-estimated context is a standard n-gram technique for when
//     the longer context is too sparse (here: never seen at all).
//
//  3. UNIFORM FLOOR: else every key is equally likely, 1/V. This is what a
//     completely unseen context degrades to, and it guarantees we never return
//     a zero probability or crash on a novel context.
//
//  4. EMPTY MODEL: nothing observed yet -> return nil.
//
// WHY ADD-ONE SMOOTHING AT ALL (the dissertation talking point):
// The raw maximum-likelihood estimate is count(k)/total. Its fatal flaw is that
// any transition never observed gets probability EXACTLY ZERO — the model
// asserts it can *never* happen, which is far too confident from limited data
// and makes the model brittle (one unseen-but-plausible transition poisons
// downstream reasoning). Add-one smoothing pretends we saw every possible
// key once more than we did: (count+1)/(total+V). That shaves a little
// probability off the observed keys and redistributes it so nothing is ever
// impossible — the same reason n-gram language models smooth, applied here to
// cache-access prediction.
//
// NOTE ON THE RETURNED SLICE: we return only the OBSERVED candidates for the
// chosen level (plus, in the uniform case, the whole vocab). Their scores use
// the smoothed denominator (total + V), so they intentionally sum to slightly
// LESS than 1 — the missing mass is the smoothing reserve spread over the keys
// never seen in this context, which we don't bother enumerating (that would be
// the entire keyspace on every call).
func (m *Markov) Predict(prev2, prev1 string) []ScoredKey {
	m.mu.Lock()
	defer m.mu.Unlock()

	V := len(m.vocab)
	if V == 0 {
		return nil // model has learned nothing yet
	}

	// 1) Second-order, if this exact context has been seen.
	if counts, ok := m.second[context{prev2: prev2, prev1: prev1}]; ok {
		return laplaceScore(counts, V)
	}
	// 2) First-order backoff.
	if counts, ok := m.first[prev1]; ok {
		return laplaceScore(counts, V)
	}
	// 3) Uniform floor over the whole vocabulary.
	out := make([]ScoredKey, 0, V)
	p := 1.0 / float64(V)
	for k := range m.vocab {
		out = append(out, ScoredKey{Key: k, Score: p})
	}
	sortScored(out)
	return out
}

// laplaceScore turns a context's raw counts into add-one-smoothed, sorted
// ScoredKeys. total is the sum of counts for the context; V is the vocab size.
func laplaceScore(counts map[string]int, V int) []ScoredKey {
	total := 0
	for _, c := range counts {
		total += c
	}
	denom := float64(total + V) // add-one over V possible keys adds V to total
	out := make([]ScoredKey, 0, len(counts))
	for k, c := range counts {
		out = append(out, ScoredKey{Key: k, Score: float64(c+1) / denom})
	}
	sortScored(out)
	return out
}

// sortScored orders by descending score, breaking ties by ascending key so the
// output is deterministic (important for stable tests and reproducible
// eviction decisions in Milestone 5).
func sortScored(s []ScoredKey) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Score != s[j].Score {
			return s[i].Score > s[j].Score
		}
		return s[i].Key < s[j].Key
	})
}
