package store

import (
	"strconv"
	"sync"
	"testing"

	"predikv/eviction"
)

// Compile-time proof that the store's access log satisfies the eviction
// package's AccessSource interface. This is the decoupling contract from
// Milestone 3 task 3: if the log ever stopped implementing the interface the
// Markov predictor reads through, this line would fail to compile.
var _ eviction.AccessSource = (*AccessLog)(nil)

func TestSetGet(t *testing.T) {
	s := New(0, eviction.NewLRU()) // 0 == unbounded

	// Missing key: value zero, ok=false.
	if _, ok := s.Get("nope"); ok {
		t.Fatalf("expected missing key to report ok=false")
	}

	s.Set("foo", "bar")
	got, ok := s.Get("foo")
	if !ok || got != "bar" {
		t.Fatalf("Get(foo) = %q,%v; want \"bar\",true", got, ok)
	}

	// Set overwrites.
	s.Set("foo", "baz")
	if got, _ := s.Get("foo"); got != "baz" {
		t.Fatalf("after overwrite Get(foo) = %q; want \"baz\"", got)
	}
}

// TestEmptyValueVsMissing pins down the distinction the RESP nil reply relies
// on: an empty-string value is PRESENT (ok=true), which is different from a
// missing key (ok=false).
func TestEmptyValueVsMissing(t *testing.T) {
	s := New(0, eviction.NewLRU())
	s.Set("empty", "")
	if got, ok := s.Get("empty"); !ok || got != "" {
		t.Fatalf("Get(empty) = %q,%v; want \"\",true", got, ok)
	}
	if _, ok := s.Get("absent"); ok {
		t.Fatalf("absent key should report ok=false")
	}
}

func TestDelete(t *testing.T) {
	s := New(0, eviction.NewLRU())
	s.Set("k", "v")

	if !s.Delete("k") {
		t.Fatalf("Delete of existing key should return true")
	}
	if _, ok := s.Get("k"); ok {
		t.Fatalf("key should be gone after Delete")
	}
	// Deleting a missing key is a no-op returning false, not an error.
	if s.Delete("k") {
		t.Fatalf("Delete of missing key should return false")
	}
}

// TestLRUEvictionAcceptanceScenario is the exact scenario from the Milestone 2
// acceptance criteria: with capacity 3, fill with A,B,C, then TOUCH A (so it is
// no longer the oldest), then insert D. Because A was touched it must survive,
// and the genuine least-recently-used key (B) must be the one evicted.
//
// This is the "fair baseline" check: if the store were faking LRU or ignoring
// the GET-as-touch, A would be wrongly evicted.
func TestLRUEvictionAcceptanceScenario(t *testing.T) {
	s := New(3, eviction.NewLRU())

	s.Set("A", "1")
	s.Set("B", "2")
	s.Set("C", "3") // store now full: order oldest->newest is A, B, C

	// Touch A via GET. A becomes most-recently-used; order is now B, C, A.
	if _, ok := s.Get("A"); !ok {
		t.Fatalf("A should be present before eviction")
	}

	// Insert a 4th distinct key -> over capacity -> evict the LRU key, which is
	// now B (A was rescued by the touch, C is newer than B).
	s.Set("D", "4")

	if s.Len() != 3 {
		t.Fatalf("store size = %d; want 3 (capacity)", s.Len())
	}
	assertPresent(t, s, "A") // survived because it was touched
	assertPresent(t, s, "C")
	assertPresent(t, s, "D")
	assertAbsent(t, s, "B") // correct LRU victim
}

// TestOverwriteDoesNotEvict checks that re-SETting an existing key does not
// count as growth and therefore never triggers an eviction.
func TestOverwriteDoesNotEvict(t *testing.T) {
	s := New(2, eviction.NewLRU())
	s.Set("A", "1")
	s.Set("B", "2") // full at 2
	s.Set("A", "1-updated")

	if s.Len() != 2 {
		t.Fatalf("size = %d; want 2 (overwrite must not grow or evict)", s.Len())
	}
	assertPresent(t, s, "A")
	assertPresent(t, s, "B")
	if v, _ := s.Get("A"); v != "1-updated" {
		t.Fatalf("A = %q; want the updated value", v)
	}
}

// TestUnboundedNeverEvicts confirms capacity 0 keeps everything.
func TestUnboundedNeverEvicts(t *testing.T) {
	s := New(0, eviction.NewLRU())
	for i := 0; i < 1000; i++ {
		s.Set(strconv.Itoa(i), "v")
	}
	if s.Len() != 1000 {
		t.Fatalf("unbounded store size = %d; want 1000", s.Len())
	}
}

// TestConcurrentAccessSafety hammers the store from many goroutines at once.
// Run with `go test -race` (needs CGO+gcc on Windows) to prove there are no
// data races; even without -race it will surface a panic if the map/LRU were
// ever mutated without the lock. Capacity is bounded so eviction runs
// concurrently with reads and writes — the most contended path.
func TestConcurrentAccessSafety(t *testing.T) {
	s := New(64, eviction.NewLRU()) // small capacity so eviction fires constantly under load

	const goroutines = 50
	const opsEach = 2000

	var wg sync.WaitGroup
	wg.Add(goroutines + 1)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < opsEach; i++ {
				// Keys drawn from a small space so goroutines collide on the
				// same keys — maximising contention and the chance of catching
				// an unsynchronised access.
				key := "k" + strconv.Itoa((id+i)%100)
				switch i % 3 {
				case 0:
					s.Set(key, "v")
				case 1:
					s.Get(key)
				case 2:
					s.Delete(key)
				}
			}
		}(g)
	}
	// A separate reader draining the access log while the others mutate it, so
	// -race exercises concurrent Store writes vs AccessLog reads across the
	// package boundary (the path the Markov predictor will use).
	go func() {
		defer wg.Done()
		for i := 0; i < opsEach; i++ {
			_ = s.AccessLog().Recent(50)
		}
	}()
	wg.Wait()

	// The store must never exceed its capacity, no matter the interleaving.
	if s.Len() > 64 {
		t.Fatalf("size = %d exceeds capacity 64 after concurrent load", s.Len())
	}
}

// TestStoreLogsAccessesInOrder is Milestone 3's criterion 1: after a run of
// GET/SET calls, we can retrieve the last N accessed keys in order. It also
// pins the "what counts as an access" rules: GET hits and SETs are logged; GET
// misses and DELetes are not.
func TestStoreLogsAccessesInOrder(t *testing.T) {
	s := New(0, eviction.NewLRU())

	s.Set("a", "1")      // logged: a
	s.Set("b", "2")      // logged: a, b
	s.Get("a")           // hit  -> logged: a, b, a
	s.Get("missing")     // miss -> NOT logged
	s.Delete("b")        // del  -> NOT logged
	s.Set("a", "1-again") // overwrite still counts -> logged: a, b, a, a

	got := s.AccessLog().Recent(10)
	want := []string{"a", "b", "a", "a"}
	if !eq(got, want) {
		t.Fatalf("access sequence = %v; want %v", got, want)
	}
}

// --- small test helpers ---

func assertPresent(t *testing.T, s *Store, key string) {
	t.Helper()
	if _, ok := s.Get(key); !ok {
		t.Fatalf("expected key %q to be present", key)
	}
}

func assertAbsent(t *testing.T, s *Store, key string) {
	t.Helper()
	if _, ok := s.Get(key); ok {
		t.Fatalf("expected key %q to be evicted/absent", key)
	}
}
