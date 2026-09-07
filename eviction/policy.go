package eviction

// EvictionPolicy is the strategy the store uses to decide WHICH key to drop
// when it is full. Making it an interface is what lets us A/B benchmark plain
// LRU against the Markov predictor (Milestone 6) by swapping one line — both
// *LRU and *MarkovPolicy implement this, selected at startup by the -policy
// flag.
//
// The three methods keep the policy's bookkeeping in lock-step with the store's
// key set:
//
//   - OnAccess(key): the store calls this on every successful GET (hit) and
//     SET, i.e. every time a key is "used". The policy records recency and (for
//     the Markov policy) folds the access into its model.
//
//   - Remove(key): the store calls this whenever a key leaves the store — on an
//     explicit DELETE, and right after an eviction. WHY THIS EXISTS beyond the
//     spec's two-method sketch: without it, a DELETEd key would linger in the
//     policy's structures and SelectVictim could return a key that is no longer
//     in the store, so the store would "evict" nothing and stay over capacity.
//     Remove keeps the policy and the store's key set identical.
//
//   - SelectVictim(): returns the key the policy would evict next, WITHOUT
//     removing it (a pure query). The store deletes that key from its map and
//     then calls Remove(key). ok is false only when the policy is tracking no
//     keys at all.
//
// THREADING: policies are only ever touched while the store holds its own
// mutex, so — exactly like the LRU tracker — they do not lock themselves. The
// store's single lock serialises all access.
type EvictionPolicy interface {
	OnAccess(key string)
	Remove(key string)
	SelectVictim() (key string, ok bool)
}

// Compile-time proof that both concrete policies satisfy the interface. If
// either ever drifts out of shape, the package stops compiling here rather than
// failing mysteriously at the call site.
var (
	_ EvictionPolicy = (*LRU)(nil)
	_ EvictionPolicy = (*LFU)(nil)
	_ EvictionPolicy = (*MarkovPolicy)(nil)
)
