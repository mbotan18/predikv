package eviction

import "testing"

// drainOrder repeatedly selects-and-removes the victim until empty and returns
// the keys in the order they left, i.e. least-recently-used first. Handy for
// asserting the full recency ordering in one shot. (SelectVictim is a pure
// query now, so we call Remove to actually advance — mirroring what the store
// does on a real eviction.)
func drainOrder(l *LRU) []string {
	var out []string
	for {
		k, ok := l.SelectVictim()
		if !ok {
			return out
		}
		l.Remove(k)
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
	l.OnAccess("A") // oldest
	l.OnAccess("B")
	l.OnAccess("C") // youngest -> order oldest..youngest: A, B, C

	// Re-access A: it should jump to youngest, giving B, C, A.
	l.OnAccess("A")

	got := drainOrder(l)
	want := []string{"B", "C", "A"} // evicted least-recently-used first
	if !equal(got, want) {
		t.Fatalf("eviction order = %v; want %v", got, want)
	}
}

// TestSelectVictimReturnsLRU checks SelectVictim names the least-recently-used
// key, and that it is a pure query until Remove is called.
func TestSelectVictimReturnsLRU(t *testing.T) {
	l := NewLRU()
	for _, k := range []string{"x", "y", "z"} { // z youngest, x oldest
		l.OnAccess(k)
	}
	got, ok := l.SelectVictim()
	if !ok || got != "x" {
		t.Fatalf("SelectVictim = %q,%v; want \"x\",true (the oldest)", got, ok)
	}
	// Pure query: nothing removed yet.
	if l.Len() != 3 {
		t.Fatalf("Len after SelectVictim (no Remove) = %d; want 3", l.Len())
	}
	l.Remove(got)
	if l.Len() != 2 {
		t.Fatalf("Len after Remove = %d; want 2", l.Len())
	}
}

// TestRemoveThenEvict verifies that explicitly removing a key takes it out of
// the eviction order entirely (it must not resurface as a victim).
func TestRemoveThenEvict(t *testing.T) {
	l := NewLRU()
	l.OnAccess("A")
	l.OnAccess("B")
	l.OnAccess("C")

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
		l.OnAccess(k)
	}
	// order: a,b,c,d. Touch b and then a.
	l.OnAccess("b") // -> a,c,d,b
	l.OnAccess("a") // -> c,d,b,a

	got := drainOrder(l)
	want := []string{"c", "d", "b", "a"}
	if !equal(got, want) {
		t.Fatalf("order = %v; want %v", got, want)
	}
}

// TestEvictEmpty confirms selecting a victim on an empty tracker is safe and
// reports ok=false rather than panicking on the sentinels.
func TestEvictEmpty(t *testing.T) {
	l := NewLRU()
	if _, ok := l.SelectVictim(); ok {
		t.Fatalf("SelectVictim on empty LRU should return ok=false")
	}
	// And Remove of an unknown key must be a harmless no-op.
	l.Remove("ghost")
	if l.Len() != 0 {
		t.Fatalf("Len = %d; want 0", l.Len())
	}
}
