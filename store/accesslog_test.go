package store

import (
	"strconv"
	"sync"
	"testing"
)

func eq(a, b []string) bool {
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

// TestAccessLogOrder checks that Recent returns keys oldest-first within a
// not-yet-full buffer.
func TestAccessLogOrder(t *testing.T) {
	l := NewAccessLog(5)
	for _, k := range []string{"A", "B", "C"} {
		l.Append(k)
	}
	if got := l.Recent(3); !eq(got, []string{"A", "B", "C"}) {
		t.Fatalf("Recent(3) = %v; want [A B C]", got)
	}
	// Asking for more than we have returns just what exists.
	if got := l.Recent(10); !eq(got, []string{"A", "B", "C"}) {
		t.Fatalf("Recent(10) = %v; want [A B C]", got)
	}
	// Asking for fewer returns the most recent ones, still in order.
	if got := l.Recent(2); !eq(got, []string{"B", "C"}) {
		t.Fatalf("Recent(2) = %v; want [B C]", got)
	}
}

// TestAccessLogWrapsAtCap is the acceptance criterion: once past capacity the
// buffer must overwrite the oldest entries rather than grow unbounded.
func TestAccessLogWrapsAtCap(t *testing.T) {
	const cap = 3
	l := NewAccessLog(cap)
	// Append 5 keys into a size-3 log. The two oldest (A, B) must fall off.
	for _, k := range []string{"A", "B", "C", "D", "E"} {
		l.Append(k)
	}

	if l.Len() != cap {
		t.Fatalf("Len = %d; want %d (must not grow past cap)", l.Len(), cap)
	}
	if l.Cap() != cap {
		t.Fatalf("Cap = %d; want %d", l.Cap(), cap)
	}
	// Only the last 3 survive, in order.
	if got := l.Recent(cap); !eq(got, []string{"C", "D", "E"}) {
		t.Fatalf("Recent = %v; want [C D E] (A,B should have wrapped away)", got)
	}
	// Underlying array stays exactly cap long — memory is bounded.
	if len(l.buf) != cap {
		t.Fatalf("backing array len = %d; want %d", len(l.buf), cap)
	}
}

// TestAccessLogWrapMultipleTimes hammers the wrap logic well past a single lap
// to make sure the modulo arithmetic stays correct.
func TestAccessLogWrapMultipleTimes(t *testing.T) {
	l := NewAccessLog(4)
	for i := 0; i < 100; i++ {
		l.Append(strconv.Itoa(i))
	}
	// After 100 appends into a size-4 ring, the last four are 96,97,98,99.
	want := []string{"96", "97", "98", "99"}
	if got := l.Recent(4); !eq(got, want) {
		t.Fatalf("Recent(4) after 100 appends = %v; want %v", got, want)
	}
}

// TestAccessLogEmpty confirms an empty log is safe to read.
func TestAccessLogEmpty(t *testing.T) {
	l := NewAccessLog(8)
	if got := l.Recent(5); len(got) != 0 {
		t.Fatalf("Recent on empty log = %v; want empty", got)
	}
	if l.Len() != 0 {
		t.Fatalf("Len = %d; want 0", l.Len())
	}
}

// TestAccessLogDefaultsOnBadCap makes sure a non-positive capacity does not
// produce a zero-length buffer (which would divide-by-zero on Append).
func TestAccessLogDefaultsOnBadCap(t *testing.T) {
	l := NewAccessLog(0)
	if l.Cap() != defaultLogCap {
		t.Fatalf("Cap = %d; want default %d", l.Cap(), defaultLogCap)
	}
	l.Append("x") // must not panic
	if got := l.Recent(1); !eq(got, []string{"x"}) {
		t.Fatalf("Recent(1) = %v; want [x]", got)
	}
}

// TestAccessLogConcurrent exercises concurrent appends and reads so `go test
// -race` can prove the log's own mutex is sufficient.
func TestAccessLogConcurrent(t *testing.T) {
	l := NewAccessLog(128)
	var wg sync.WaitGroup
	wg.Add(20)
	for g := 0; g < 20; g++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				l.Append("k" + strconv.Itoa(id))
				_ = l.Recent(10)
			}
		}(g)
	}
	wg.Wait()
	if l.Len() != 128 {
		t.Fatalf("Len = %d; want 128 (full)", l.Len())
	}
}
