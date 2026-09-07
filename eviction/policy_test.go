package eviction

import "testing"

// feed applies the same access sequence to a policy via OnAccess, exactly as
// the store would on a run of GET/SET calls.
func feed(p EvictionPolicy, seq []string) {
	for _, k := range seq {
		p.OnAccess(k)
	}
}

// TestMarkovRetainsPredictedNextKey is Milestone 5's acceptance criterion 1:
// under memory pressure the Markov policy KEEPS the key it predicts will be
// accessed next, in a scenario where plain LRU would have evicted exactly that
// key. This proves the two policies diverge and that Markov makes the better
// choice for the pattern.
//
// Access sequence (fed to both policies):
//
//	A B C A B C D A B      (ticks 1..9)
//
// Why this sequence is the trap:
//   - The pattern "A then B" is always followed by C (learned twice), so with
//     the current context (A,B) — the last two accesses — C is the strongly
//     predicted next key.
//   - BUT C is also the LEAST-recently-used cached key: its last access was at
//     tick 6, older than D(7), A(8), B(9). So plain LRU picks C as its victim.
//
// A plain-LRU cache would therefore evict C right before it is about to be
// requested again — the worst possible choice. The Markov policy should instead
// keep C and evict something with no predictive value.
//
// Hand-computed Markov scores. The forward lookahead from context (A,B) walks
// the learned cycle A->B->C->A->B->C..., giving future weights C=1.0, A=0.9,
// B=0.81 (B is the MRU key, so it is excluded from eviction anyway). Recency is
// normalized over the cached keys (0=oldest,1=newest) and weighted by beta=0.25:
//
//	future:  C=1.00, A=0.90, D=0.00           recency: C=0.000, D=0.333, A=0.667
//	score(C) = 1.00 + 0.25*0.000 = 1.000
//	score(A) = 0.90 + 0.25*0.667 = 1.067
//	score(D) = 0.00 + 0.25*0.333 = 0.083   <-- lowest  => Markov victim
//
// So D (not on the predicted path) is evicted, and C — the key about to be
// needed and the one LRU throws away — is retained.
func TestMarkovRetainsPredictedNextKey(t *testing.T) {
	seq := []string{"A", "B", "C", "A", "B", "C", "D", "A", "B"}

	lru := NewLRU()
	feed(lru, seq)
	mk := NewMarkovPolicy()
	feed(mk, seq)

	lruVictim, ok := lru.SelectVictim()
	if !ok || lruVictim != "C" {
		t.Fatalf("LRU victim = %q,%v; want C (the least-recently-used)", lruVictim, ok)
	}

	mkVictim, ok := mk.SelectVictim()
	if !ok {
		t.Fatalf("Markov SelectVictim returned ok=false")
	}
	if mkVictim == "C" {
		t.Fatalf("Markov evicted C — but C is the predicted-next key; it should be retained")
	}
	if mkVictim != "D" {
		t.Fatalf("Markov victim = %q; want D (lowest combined score)", mkVictim)
	}

	// The two policies must genuinely diverge for this test to mean anything.
	if lruVictim == mkVictim {
		t.Fatalf("policies did not diverge; both chose %q", lruVictim)
	}

	// And the reason they diverge: the model really does rank C as next after
	// (A,B). This is what makes keeping C the better choice.
	preds := mk.Model().Predict("A", "B")
	if len(preds) == 0 || preds[0].Key != "C" {
		t.Fatalf("model top prediction after (A,B) = %v; want C on top", preds)
	}
}

// TestMarkovColdStartMatchesLRU checks the safety net: when the model has no
// useful signal (every context so far is unique, so prediction is uniform), the
// prediction term is the same constant for every key and cannot re-rank
// anything — so the Markov policy degrades gracefully to plain LRU and evicts
// the oldest key. This is why we keep the recency term instead of predicting
// alone.
func TestMarkovColdStartMatchesLRU(t *testing.T) {
	seq := []string{"A", "B", "C", "D"} // no repeats -> no learned pattern

	lru := NewLRU()
	feed(lru, seq)
	mk := NewMarkovPolicy()
	feed(mk, seq)

	lruVictim, _ := lru.SelectVictim()
	mkVictim, _ := mk.SelectVictim()
	if lruVictim != "A" {
		t.Fatalf("LRU victim = %q; want A (oldest)", lruVictim)
	}
	if mkVictim != lruVictim {
		t.Fatalf("cold-start Markov victim = %q; want same as LRU (%q)", mkVictim, lruVictim)
	}
}

// TestPolicyRemoveKeepsInSync makes sure Remove drops a key from victim
// consideration for both policies (the store relies on this after DELETE and
// after an eviction).
func TestPolicyRemoveKeepsInSync(t *testing.T) {
	for _, p := range []EvictionPolicy{NewLRU(), NewMarkovPolicy()} {
		feed(p, []string{"A", "B", "C"})
		p.Remove("A") // A was the oldest; removing it should change the victim
		v, ok := p.SelectVictim()
		if !ok {
			t.Fatalf("%T: SelectVictim ok=false after Remove", p)
		}
		if v == "A" {
			t.Fatalf("%T: victim = A after it was Removed; policy out of sync", p)
		}
	}
}
