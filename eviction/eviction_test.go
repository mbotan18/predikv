package eviction

import "testing"

// drainOrder repeatedly evicts until empty and returns the keys in the order
// they were evicted, i.e. least-recently-used first. Handy for asserting the
// full recency ordering in one shot.
func drainOrder(l *LRU) []string {
	var out []string
	for {
		k, ok := l.Evict()
		if !ok {
			return out
		}
		out = append(out, k)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestEvictionOrder checks the core LRU invariant: keys come out oldest-first,
// and re-accessing a key makes it youngest.
func TestEvictionOrder(t *testing.T) {
	l := NewLRU()
	l.RecordAccess("A") // oldest
	l.RecordAccess("B")
	l.RecordAccess("C") // youngest -> order oldest..youngest: A, B, C

	// Re-access A: it should jump to youngest, giving B, C, A.
	l.RecordAccess("A")

	got := drainOrder(l)
	want := []string{"B", "C", "A"} // evicted least-recently-used first
	if !equal(got, want) {
		t.Fatalf("eviction order = %v; want %v", got, want)
	}
}

// TestEvictReturnsLRU checks a single Evict pops exactly the least-recently-used
// key and no other.
func TestEvictReturnsLRU(t *testing.T) {
	l := NewLRU()
	for _, k := range []string{"x", "y", "z"} { // z youngest, x oldest
		l.RecordAccess(k)
	}
	got, ok := l.Evict()
	if !ok || got != "x" {
		t.Fatalf("Evict = %q,%v; want \"x\",true (the oldest)", got, ok)
	}
	if l.Len() != 2 {
		t.Fatalf("Len after one Evict = %d; want 2", l.Len())
	}
}

// TestRemoveThenEvict verifies that explicitly removing a key takes it out of
// the eviction order entirely (it must not resurface as a victim).
func TestRemoveThenEvict(t *testing.T) {
	l := NewLRU()
	l.RecordAccess("A")
	l.RecordAccess("B")
	l.RecordAccess("C")

	l.Remove("B") // B is gone; order is now A (oldest), C (youngest)

	got := drainOrder(l)
	want := []string{"A", "C"}
	if !equal(got, want) {
		t.Fatalf("order after Remove(B) = %v; want %v", got, want)
	}
}

// TestReaccessUpdatesRecency is a fuller ordering check with several touches.
func TestReaccessUpdatesRecency(t *testing.T) {
	l := NewLRU()
	for _, k := range []string{"a", "b", "c", "d"} {
		l.RecordAccess(k)
	}
	// order: a,b,c,d. Touch b and then a.
	l.RecordAccess("b") // -> a,c,d,b
	l.RecordAccess("a") // -> c,d,b,a

	got := drainOrder(l)
	want := []string{"c", "d", "b", "a"}
	if !equal(got, want) {
		t.Fatalf("order = %v; want %v", got, want)
	}
}

// TestEvictEmpty confirms evicting an empty tracker is safe and reports ok=false
// rather than panicking on the sentinels.
func TestEvictEmpty(t *testing.T) {
	l := NewLRU()
	if _, ok := l.Evict(); ok {
		t.Fatalf("Evict on empty LRU should return ok=false")
	}
	// And Remove of an unknown key must be a harmless no-op.
	l.Remove("ghost")
	if l.Len() != 0 {
		t.Fatalf("Len = %d; want 0", l.Len())
	}
}
