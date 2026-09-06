package store

import "sync"

// defaultLogCap bounds how many recent accesses we remember. The spec suggests
// ~10,000: enough history for the Markov model (Milestone 4) to learn stable
// transition frequencies, while capping memory at a fixed, predictable size no
// matter how long the server runs.
const defaultLogCap = 10_000

// AccessLog is a fixed-capacity, thread-safe record of the most recent keys
// accessed (successful GETs and SETs), in the order they happened. Milestone 4
// will train a Markov chain on this sequence to predict which key is likely to
// be accessed next.
//
// WHY A RING BUFFER (rather than an ever-growing slice we trim)?
// We only ever care about the last N accesses. A ring buffer gives us that with
// FIXED memory and O(1) appends: we keep one backing array of size cap and just
// overwrite the oldest slot when we wrap around, so there is no reallocation,
// no copying on append, and no unbounded growth over a long-running server. The
// naive alternative — append to a slice and reslice `buf = buf[1:]` once it is
// full — either keeps the underlying array growing (a memory leak) or forces a
// copy on every append. The ring buffer avoids both.
//
// GLOBAL, not per-connection (a decision the spec asks us to make):
// There is ONE AccessLog inside the single shared Store, so it records the
// interleaved access stream across ALL client connections. That is deliberate:
// predikv is a SHARED cache, so the thing actually worth predicting is the
// global order in which keys get hit — not any one client's private order. A
// per-connection log would also fragment the data (each client sees too few
// accesses to learn stable transitions) and would not survive that client
// disconnecting. The trade-off is that unrelated clients interleaving their
// accesses adds noise to the sequence; we accept that because real cache
// traffic is a shared stream anyway. (See the README design-decisions section.)
type AccessLog struct {
	mu sync.Mutex // AccessLog is self-contained: it locks itself rather than
	// relying on the Store's lock, because it is handed out (via an interface)
	// to the eviction package, which may read it independently of Store ops.

	buf  []string // backing array of fixed length == capacity
	cap  int      // capacity (len(buf))
	next int      // index of the slot the NEXT append will write to
	size int      // number of valid entries currently stored (0..cap)
}

// NewAccessLog returns a log holding at most capacity entries. A capacity <= 0
// falls back to the default so the store is never handed a zero-length buffer
// (which would make Append divide by zero on the modulo).
func NewAccessLog(capacity int) *AccessLog {
	if capacity <= 0 {
		capacity = defaultLogCap
	}
	return &AccessLog{
		buf: make([]string, capacity),
		cap: capacity,
	}
}

// Append records one access. When the buffer is full it overwrites the oldest
// entry — that is the ring "wrapping around". O(1), no allocation.
func (a *AccessLog) Append(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.buf[a.next] = key
	// Advance the write cursor, wrapping to 0 after the last slot. The modulo is
	// what turns the flat array into a ring.
	a.next = (a.next + 1) % a.cap
	// size grows until the buffer is full, then stays pinned at cap (every
	// further append overwrites an old slot rather than adding a new one).
	if a.size < a.cap {
		a.size++
	}
}

// Recent returns up to the last n accessed keys, in chronological order
// (oldest of those n first, most recent last) — the order the Markov model will
// walk to count key->next-key transitions. If fewer than n accesses have
// happened, it returns all of them. The returned slice is a fresh copy, so the
// caller can read it safely while new appends continue.
func (a *AccessLog) Recent(n int) []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	if n > a.size {
		n = a.size
	}
	out := make([]string, n)
	// The most recent entry is at (next-1); the oldest of the last n is n slots
	// before `next`. Compute that start index modulo cap, and add cap before the
	// second modulo so a negative intermediate wraps correctly.
	start := ((a.next-n)%a.cap + a.cap) % a.cap
	for i := 0; i < n; i++ {
		out[i] = a.buf[(start+i)%a.cap]
	}
	return out
}

// Len reports how many entries are currently stored (0..cap).
func (a *AccessLog) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.size
}

// Cap reports the fixed capacity of the log.
func (a *AccessLog) Cap() int { return a.cap }
