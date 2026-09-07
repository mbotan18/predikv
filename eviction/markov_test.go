package eviction

import (
	"math"
	"testing"
)

// The training sequence used across these tests. Walking it produces these
// second-order transitions (prev2,prev1 -> next):
//
//	(A,B)->C, (B,C)->A, (C,A)->B, (A,B)->C, (B,C)->A, (C,A)->B, (A,B)->D
//
// so the key context (A,B) is followed by C twice and D once, and the
// vocabulary is {A,B,C,D} (V = 4).
var trainingSeq = []string{"A", "B", "C", "A", "B", "C", "A", "B", "D"}

const eps = 1e-9

func approx(a, b float64) bool { return math.Abs(a-b) < eps }

// TestSecondOrderTopCandidate is acceptance criterion 1: given the repeating
// pattern, Predict("A","B") must favour C, with a probability that matches the
// hand-calculated Laplace value.
//
// Hand calculation for context (A,B): counts {C:2, D:1}, total=3, V=4.
//
//	P(C|A,B) = (2+1)/(3+4) = 3/7
//	P(D|A,B) = (1+1)/(3+4) = 2/7
func TestSecondOrderTopCandidate(t *testing.T) {
	m := NewMarkov()
	m.Train(trainingSeq)

	got := m.Predict("A", "B")
	if len(got) != 2 {
		t.Fatalf("Predict(A,B) returned %d candidates; want 2 (C and D). got=%v", len(got), got)
	}
	// Ranked most-likely first.
	if got[0].Key != "C" {
		t.Fatalf("top candidate = %q; want C", got[0].Key)
	}
	if !approx(got[0].Score, 3.0/7.0) {
		t.Fatalf("P(C|A,B) = %v; want 3/7 = %v", got[0].Score, 3.0/7.0)
	}
	if got[1].Key != "D" || !approx(got[1].Score, 2.0/7.0) {
		t.Fatalf("second candidate = %v; want D at 2/7 = %v", got[1], 2.0/7.0)
	}
	// Sanity: C strictly beats D.
	if !(got[0].Score > got[1].Score) {
		t.Fatalf("expected C to outrank D")
	}
}

// TestFirstOrderBackoff checks the fallback for an unseen SECOND-order context
// whose first key HAS been seen first-order. Context (D,A) was never observed
// as a pair, so we back off to the first-order model for prev1="A".
//
// First-order counts for A: A is followed by B three times -> {B:3}. total=3,
// V=4, so P(B|A) = (3+1)/(3+4) = 4/7.
func TestFirstOrderBackoff(t *testing.T) {
	m := NewMarkov()
	m.Train(trainingSeq)

	got := m.Predict("D", "A") // (D,A) never seen; prev1 "A" has been seen
	if len(got) != 1 || got[0].Key != "B" {
		t.Fatalf("backoff Predict(D,A) = %v; want single candidate B", got)
	}
	if !approx(got[0].Score, 4.0/7.0) {
		t.Fatalf("P(B|A) via backoff = %v; want 4/7 = %v", got[0].Score, 4.0/7.0)
	}
}

// TestUniformFallbackUnseenContext is acceptance criterion 2: the unseen (B,D)
// context must NOT crash or return zero probability. Neither the pair (B,D) nor
// the prev1 "D" was ever seen (D is the last key, so it never precedes
// anything), so we degrade to the uniform floor: every key in the vocab of 4
// gets probability 1/4.
func TestUniformFallbackUnseenContext(t *testing.T) {
	m := NewMarkov()
	m.Train(trainingSeq)

	got := m.Predict("B", "D")
	if len(got) != 4 {
		t.Fatalf("uniform fallback returned %d keys; want all 4 of vocab. got=%v", len(got), got)
	}
	var sum float64
	for _, sk := range got {
		if !approx(sk.Score, 0.25) {
			t.Fatalf("uniform P(%s) = %v; want 0.25", sk.Key, sk.Score)
		}
		if sk.Score <= 0 {
			t.Fatalf("smoothing must never yield a zero/negative probability; got %v for %s", sk.Score, sk.Key)
		}
		sum += sk.Score
	}
	if !approx(sum, 1.0) {
		t.Fatalf("uniform distribution sums to %v; want 1.0", sum)
	}
}

// TestEmptyModel confirms predicting before any training is safe (returns nil,
// no panic, no divide-by-zero on V=0).
func TestEmptyModel(t *testing.T) {
	m := NewMarkov()
	if got := m.Predict("A", "B"); got != nil {
		t.Fatalf("empty model Predict = %v; want nil", got)
	}
}

// TestOnlineMatchesBatch proves the online path (Observe, one key at a time)
// builds the identical model as bulk Train — i.e. the model really is updated
// incrementally as accesses arrive.
func TestOnlineMatchesBatch(t *testing.T) {
	online := NewMarkov()
	for _, k := range trainingSeq {
		online.Observe(k)
	}
	batch := NewMarkov()
	batch.Train(trainingSeq)

	for _, ctx := range [][2]string{{"A", "B"}, {"B", "C"}, {"C", "A"}} {
		o := online.Predict(ctx[0], ctx[1])
		b := batch.Predict(ctx[0], ctx[1])
		if len(o) != len(b) {
			t.Fatalf("context %v: online len %d != batch len %d", ctx, len(o), len(b))
		}
		for i := range o {
			if o[i].Key != b[i].Key || !approx(o[i].Score, b[i].Score) {
				t.Fatalf("context %v position %d: online %v != batch %v", ctx, i, o[i], b[i])
			}
		}
	}
}

// fakeSource is a stand-in AccessSource so we can test LearnFrom without
// importing the store package (which would create an import cycle, since store
// imports eviction).
type fakeSource struct{ seq []string }

func (f fakeSource) Recent(n int) []string {
	if n >= len(f.seq) {
		return f.seq
	}
	return f.seq[len(f.seq)-n:]
}

// TestLearnFromAccessSource checks the model can be warmed from anything
// implementing the Milestone 3 AccessSource interface, and gets the same result
// as training on the slice directly.
func TestLearnFromAccessSource(t *testing.T) {
	m := NewMarkov()
	m.LearnFrom(fakeSource{seq: trainingSeq}, 100)

	got := m.Predict("A", "B")
	if len(got) != 2 || got[0].Key != "C" || !approx(got[0].Score, 3.0/7.0) {
		t.Fatalf("LearnFrom result = %v; want C at 3/7 on top", got)
	}
}
