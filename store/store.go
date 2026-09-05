// Package store holds predikv's in-memory key-value data.
//
// MILESTONE 1 SCOPE: this is a plain map with NO locking. The Milestone 1
// server accepts and fully handles one connection at a time (single-threaded),
// so no two goroutines ever touch the map concurrently and a mutex would be
// dead weight. Milestone 2 introduces a goroutine per connection and will add
// synchronisation here (the spec asks us to choose and justify sync.RWMutex vs
// a sharded map at that point). Keeping the lock-free version first makes that
// change, and the reason for it, explicit in the git history.
package store

// Store is an in-memory string-to-string map. Values are stored as plain Go
// strings; in Go a string is an immutable byte sequence, so it is binary-safe
// and can hold whatever bytes a RESP bulk string carried.
type Store struct {
	data map[string]string
}

// New returns an empty, ready-to-use Store.
func New() *Store {
	return &Store{
		// Pre-create the map. A nil map can be read from but panics on write,
		// so we must make() it before any Set.
		data: make(map[string]string),
	}
}

// Get returns the value for key and whether it was present. Returning the
// boolean (the "comma ok" idiom) lets callers distinguish a missing key from a
// key whose value happens to be the empty string — a distinction the RESP nil
// reply relies on.
func (s *Store) Get(key string) (string, bool) {
	v, ok := s.data[key]
	return v, ok
}

// Set stores value under key, overwriting any existing value (Redis SET
// semantics: it always succeeds and replaces).
func (s *Store) Set(key, value string) {
	s.data[key] = value
}

// Delete removes key and reports whether it existed. The boolean lets the DEL
// command reply with the correct count (1 if something was removed, 0 if the
// key was already absent). Deleting a missing key is a no-op, not an error.
func (s *Store) Delete(key string) bool {
	_, existed := s.data[key]
	if existed {
		delete(s.data, key)
	}
	return existed
}
