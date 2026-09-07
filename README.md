# predikv

An in-memory key-value store in Go with a RESP-compatible protocol, using a
Markov-chain-based predictive eviction policy instead of standard LRU/LFU.

> **Status:** work in progress, built milestone by milestone.
> The full build spec lives in [`docs/spec.md`](docs/spec.md).
> This README is a placeholder — the complete architecture write-up, Markov
> explanation, and benchmark results are Milestone 7.

## Progress

- **Milestone 1 (done):** single-threaded TCP server speaking a subset of RESP
  (the Redis wire protocol), supporting `SET`, `GET`, `DEL` (plus `PING`).
- **Milestone 2 (done):** goroutine-per-connection concurrency, a single-mutex
  concurrency-safe store, and size-bounded LRU eviction (`-maxsize`).
- **Milestone 3 (done):** a global, fixed-size access-sequence log recording
  every successful GET/SET, exposed to the eviction package via an interface.
- **Milestone 4 (done):** a second-order Markov chain over the access sequence,
  updated online, with a `Predict` function using Laplace smoothing and
  first-order/uniform backoff. Not yet wired into eviction (that is M5).

### Run it

```
go run . -port 6380 -maxsize 1000
```

Then connect with `redis-cli -p 6380`, or (if you don't have redis-cli) use the
raw-TCP / test methods described when this milestone was delivered.

### Test it

```
go test ./...
go test -race ./...
```

## Layout

```
main.go            entrypoint: -port and -maxsize flags, starts the server
protocol/          RESP request parsing (resp.go) and reply encoding (reply.go)
store/             concurrency-safe map + Get/Set/Delete; access-sequence log
eviction/          LRU tracker; AccessSource interface (Markov policy: M4/M5)
server/            TCP listener, connection handling, command dispatch
docs/spec.md       the full build specification
```

## Design decisions (running notes)

- **Locking: a single `sync.Mutex`** (not `RWMutex`, not a sharded map). Even a
  GET mutates shared state (it updates LRU recency), so `RWMutex`'s
  concurrent-reader benefit never applies; and eviction/prediction are *global*
  across all keys, which a sharded map would fragment. Trade-off: all ops
  serialise on one lock. (Details in `store/store.go`.)
- **Access log is global, not per-connection.** There is one access-sequence
  log in the single shared store, recording the interleaved stream across all
  clients. predikv is a *shared* cache, so the useful thing to predict is the
  global order in which keys are hit — not any one client's private order. A
  per-connection log would also starve the model of data and vanish when a
  client disconnects. Trade-off: interleaving from unrelated clients adds noise,
  which we accept because real shared-cache traffic is a single stream anyway.
- **Store↔eviction stay decoupled via an interface.** The access log lives in
  `store`; the `eviction` package declares the small `AccessSource` interface it
  needs and the log satisfies it structurally, so neither package imports the
  other for this and Milestone 5 can swap eviction policies cleanly.
- **Second-order Markov chain, add-one smoothing, with backoff.** The predictor
  learns `P(next | last-two-keys)`. Second order (two keys of context) is the
  bias/variance sweet spot: more sequential structure than first-order, without
  the data-sparsity blow-up of higher orders. Predictions use Laplace (add-one)
  smoothing — `(count+1)/(total+V)` — so no plausible transition is ever
  assigned probability zero; unseen 2-key contexts back off to the first-order
  model, then to a uniform floor. Directly reuses the n-gram transition-matrix
  method from the author's text-generation dissertation, applied to cache
  access prediction. (See `eviction/markov.go`.)
