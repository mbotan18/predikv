// Package store holds predikv's in-memory key-value data.
//
// MILESTONE 2 changes vs Milestone 1:
//   - The server now runs a goroutine per connection, so multiple goroutines
//     can hit the store at once. That means every access to the shared map
//     must be synchronised, or the Go race detector (and, eventually, reality)
//     will find torn reads/writes.
//   - The store is now optionally size-bounded and evicts the least-recently-
//     used key when it grows past capacity, using the eviction.LRU tracker.
package store

import (
	"sync"

	"predikv/eviction"
)

// Store is a concurrency-safe, optionally size-bounded key-value map.
//
// LOCKING STRATEGY (a decision the spec asks us to make and justify —
// "single sync.RWMutex vs sharded map"):
//
// We use ONE plain sync.Mutex guarding the whole store. Reasoning:
//
//  1. Plain Mutex, not RWMutex. An RWMutex only helps when there are many
//     read-only operations that can safely run in parallel. But here even a GET
//     mutates shared state: it moves the key to the front of the LRU list
//     (recency update). So GET is a writer too, an RLock would be unsafe for
//     it, and RWMutex's concurrent-reader advantage would never actually apply.
//     A plain Mutex is simpler and has less overhead for this access pattern.
//
//  2. Single lock, not a sharded map. Sharding (N maps each with its own lock,
//     keyed by hash of the key) reduces contention by letting operations on
//     different shards proceed in parallel. We reject it here because our
//     eviction is GLOBAL: LRU order — and, from Milestone 4, the Markov access
//     sequence — is defined across ALL keys, not per shard. Per-shard LRU would
//     silently change eviction semantics (you'd evict the LRU *within a shard*,
//     not globally), and a per-shard Markov model would fragment the very
//     access sequence we want to learn. Keeping one global lock keeps those
//     models correct and the code easy to reason about.
//
//  3. The cost: all operations serialise on this one lock, so under very high
//     concurrency it becomes the throughput ceiling. That is an acceptable
//     trade for a portfolio project that prioritises correctness and
//     explainability. If profiling later showed this lock as the bottleneck,
//     the next step would be sharding the VALUE map for parallelism while
//     keeping a single global structure (behind its own lock) for the access
//     log the predictor needs — more complex, hence deferred.
type Store struct {
	mu       sync.Mutex
	data     map[string]string
	policy   eviction.EvictionPolicy // pluggable: LRU or Markov (Milestone 5)
	capacity int                     // 0 == unbounded (no eviction); >0 == max keys

	// log records the global sequence of accessed keys (Milestone 3) for the
	// Markov predictor to learn from (Milestone 4). It is its own thread-safe
	// type, so it is safe to hand out via AccessLog() to other packages.
	log *AccessLog
}

// New returns an empty store using the given eviction policy. capacity <= 0
// means unbounded (no eviction); a positive capacity evicts via the policy once
// there are more than capacity keys. The policy is injected (Milestone 5) so
// the same store works with either LRU or the Markov policy, chosen at startup.
func New(capacity int, policy eviction.EvictionPolicy) *Store {
	return &Store{
		data:     make(map[string]string),
		policy:   policy,
		capacity: capacity,
		log:      NewAccessLog(defaultLogCap),
	}
}

// AccessLog exposes the access-sequence log. The returned *AccessLog satisfies
// eviction.AccessSource, which is how the predictive policy (Milestone 4/5)
// will read the sequence without the two packages importing each other.
func (s *Store) AccessLog() *AccessLog { return s.log }

// Get returns the value for key and whether it was present. On a hit it records
// the access so the key becomes most-recently-used; a miss touches nothing
// (there is no key to track).
func (s *Store) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	v, ok := s.data[key]
	if ok {
		s.policy.OnAccess(key)
		s.log.Append(key) // only a successful (hit) GET counts as an access
	}
	return v, ok
}

// Set stores value under key (overwriting any existing value) and marks the key
// most-recently-used. If this INSERT pushes the store past its capacity, the
// least-recently-used key is evicted.
func (s *Store) Set(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Whether the key already existed decides if the store actually grows.
	_, existed := s.data[key]
	s.data[key] = value
	// OnAccess before the capacity check so the key we just wrote is the
	// most-recently-used and therefore can never be its own eviction victim.
	s.policy.OnAccess(key)
	s.log.Append(key) // every successful SET is an access, even an overwrite

	// Only evict when: the store is bounded, we genuinely ADDED a key (an
	// overwrite doesn't change the key count), and we are now over capacity.
	if s.capacity > 0 && !existed && len(s.data) > s.capacity {
		// The policy PICKS the victim; the store deletes it and then tells the
		// policy to forget it, keeping the two exactly in sync.
		if victim, ok := s.policy.SelectVictim(); ok {
			delete(s.data, victim)
			s.policy.Remove(victim)
		}
	}
}

// Delete removes key and reports whether it existed. It also drops the key from
// the LRU tracker so no dangling recency entry survives the value.
func (s *Store) Delete(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, existed := s.data[key]
	if existed {
		delete(s.data, key)
		s.policy.Remove(key)
	}
	return existed
}

// Len returns the current number of keys. Provided mainly so tests can assert
// on the store's size without reaching into its internals.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}
