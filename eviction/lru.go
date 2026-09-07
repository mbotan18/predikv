// Package eviction holds the cache eviction policies. For Milestone 2 that is
// just the baseline LRU (Least Recently Used) tracker; Milestone 5 will add the
// Markov predictive policy and a shared interface so the two are swappable.
//
// IMPORTANT: the LRU here tracks only the ORDER of key usage — it does not hold
// the values. The values live in store.Store's map. Keeping recency metadata
// separate from the data is what will let Milestone 5 swap LRU for the Markov
// policy without touching how values are stored.
//
// THREAD-SAFETY: LRU is deliberately NOT internally locked. Its caller
// (store.Store) already holds a mutex around every operation, so adding a lock
// here would be redundant double-locking. A type that is only ever used under
// someone else's lock should not also lock itself.
package eviction

// node is one entry in the doubly-linked list. It stores just the key plus the
// two pointers that thread it into the list.
type node struct {
	key  string
	prev *node
	next *node
}

// LRU keeps keys in most-recently-used order.
//
// WHY A DOUBLY-LINKED LIST + MAP (and not, say, timestamps + a scan)?
// An LRU cache needs three operations to all be O(1) so eviction never becomes
// the bottleneck:
//   - move an accessed key to the "most recent" end        (on every GET/SET)
//   - find & drop the "least recent" key                    (on eviction)
//   - look a key up by name to move it                       (on every access)
// A doubly-linked list gives O(1) move/remove ONCE you hold the node (a singly
// linked list can't, because removing a node needs its predecessor). A map from
// key -> *node gives O(1) "find the node for this key". Combined, every LRU op
// is O(1). Faking LRU with a timestamp per key would force an O(n) linear scan
// to find the oldest on each eviction — fine for a toy, but not a fair baseline
// to benchmark the Markov policy against, which is exactly why the spec forbids
// it. (Go's standard library has container/list, a ready-made doubly-linked
// list; we hand-roll it here so the O(1) pointer surgery is visible and
// explainable rather than hidden behind a library.)
//
// SENTINEL NODES: head and tail are two permanent "dummy" nodes that never hold
// a real key. The real nodes live strictly between them:
//
//	head <-> n_mru <-> ... <-> n_lru <-> tail
//
// head.next is the most-recently-used key; tail.prev is the least-recently-used
// (the next victim). Sentinels mean every real node always has a non-nil prev
// AND next, so insert/remove never need special-case nil checks for the ends —
// a classic linked-list simplification that removes a whole class of bugs.
type LRU struct {
	head  *node // sentinel; head.next == most-recently-used real node
	tail  *node // sentinel; tail.prev == least-recently-used real node
	index map[string]*node
}

// NewLRU returns an empty tracker with its two sentinels wired head <-> tail.
func NewLRU() *LRU {
	head := &node{}
	tail := &node{}
	head.next = tail
	tail.prev = head
	return &LRU{
		head:  head,
		tail:  tail,
		index: make(map[string]*node),
	}
}

// Len reports how many real keys are currently tracked.
func (l *LRU) Len() int { return len(l.index) }

// unlink detaches n from the list by pointing its neighbours at each other.
// Because of the sentinels, n.prev and n.next are guaranteed non-nil.
func (l *LRU) unlink(n *node) {
	n.prev.next = n.next
	n.next.prev = n.prev
	n.prev = nil // clear pointers so a reused/removed node can't leak links
	n.next = nil
}

// pushFront inserts n immediately after the head sentinel — i.e. as the new
// most-recently-used node.
func (l *LRU) pushFront(n *node) {
	n.prev = l.head
	n.next = l.head.next
	l.head.next.prev = n // old first real node now points back to n
	l.head.next = n
}

// OnAccess marks key as most-recently-used. Brand-new keys are inserted at the
// front; already-known keys are moved to the front. Both GET and SET call this,
// because in LRU terms a read "uses" a key just as much as a write does — that
// is the whole point of *recency*-based eviction. This is the LRU's
// implementation of the EvictionPolicy interface's OnAccess.
//
// (Note this is also why a plain sync.Mutex, not sync.RWMutex, guards the store:
// since even a GET mutates this list, a read-lock could not be used for GET, so
// RWMutex's concurrent-reader benefit would never apply. See store.go.)
func (l *LRU) OnAccess(key string) {
	if n, ok := l.index[key]; ok {
		// Known key: detach from its current spot and re-insert at the front.
		l.unlink(n)
		l.pushFront(n)
		return
	}
	// New key: make a node, put it at the front, and index it for O(1) lookup.
	n := &node{key: key}
	l.pushFront(n)
	l.index[key] = n
}

// Remove drops key from the tracker if present. The store calls this when a key
// is explicitly DELeted, so the LRU never keeps a dangling entry for a key that
// no longer has a value.
func (l *LRU) Remove(key string) {
	if n, ok := l.index[key]; ok {
		l.unlink(n)
		delete(l.index, key)
	}
}

// SelectVictim returns the least-recently-used key — the real node just before
// the tail sentinel — WITHOUT removing it. It is a pure query: the store, after
// deleting the returned key from its map, calls Remove to unlink it here. ok is
// false only when the tracker is empty (tail.prev has looped back to the head
// sentinel). This is the LRU's implementation of EvictionPolicy.SelectVictim.
func (l *LRU) SelectVictim() (key string, ok bool) {
	victim := l.tail.prev
	if victim == l.head {
		return "", false // empty list: head and tail sentinels are adjacent
	}
	return victim.key, true
}
