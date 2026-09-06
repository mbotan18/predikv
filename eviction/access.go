package eviction

// AccessSource is the read-only view of the key-access sequence that a
// predictive eviction policy needs in order to learn. Milestone 4's Markov
// predictor will take an AccessSource and count key->next-key transitions from
// the recent history it returns.
//
// WHY THIS INTERFACE LIVES HERE (in the CONSUMER package):
// The concrete access log lives in the `store` package (that is where GETs and
// SETs happen, so that is what can record them). But `store` already imports
// `eviction` to use the LRU tracker. If `eviction` imported `store` back to
// reach the log, we'd have an import CYCLE, which Go forbids.
//
// The fix is the idiomatic Go pattern "accept interfaces": the consumer
// (eviction) declares the small interface it needs, and the producer
// (store.AccessLog) satisfies it *structurally* — Go interfaces are implicit,
// so store.AccessLog implements AccessSource just by having a matching
// `Recent(int) []string` method, WITHOUT either package importing the other for
// this purpose. The two are wired together at a neutral site (main/server) that
// already imports both. This is exactly the decoupling the spec wants so that
// Milestone 5 can swap eviction policies cleanly.
type AccessSource interface {
	// Recent returns up to the last n accessed keys in chronological order
	// (oldest first, most recent last).
	Recent(n int) []string
}
