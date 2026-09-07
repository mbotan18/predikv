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
  first-order/uniform backoff.
- **Milestone 5 (done):** an `EvictionPolicy` interface implemented by both LRU
  and a new predictive Markov policy, selectable with `-policy lru|markov`. The
  Markov policy combines recency and prediction into a per-key score (below).

### Run it

```
go run . -port 6380 -maxsize 1000 -policy markov
```

`-policy` is `lru` (recency baseline) or `markov` (predictive); `-maxsize 0`
means unbounded (no eviction).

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

### Predictive eviction scoring formula

When the store is full, the Markov policy scores every cached key and evicts the
lowest. For a key *k*, given the last two accessed keys as context:

```
score(k) = recency(k) + α · P(k | last-two-keys)
```

- **recency(k) ∈ [0, 1]** — the key's last-access time, normalized across the
  currently cached keys (0 = oldest, 1 = newest). This is the LRU signal,
  deliberately retained.
- **P(k | context) ∈ [0, 1)** — the second-order Markov model's smoothed
  probability that *k* is the *next* key accessed (0 if the model doesn't list
  it). This is the predictive boost.
- **α ≥ 0** — prediction weight, default **2.0**. Larger α lets prediction
  override recency more aggressively.

Two rules keep it robust:

1. **The most-recently-used key is never a candidate** — evicting the key you
   just touched would break the basic LRU guarantee, so it is excluded.
2. **Recency is always kept** (never prediction-only). On cold start / novel
   keys the model returns a near-uniform distribution, which adds the same
   constant to every key and cannot re-rank them — so the policy gracefully
   degrades to plain LRU exactly when prediction has nothing to say.

Worked example (why it beats LRU on structured traffic): after the access
stream `A B C A B C D A B`, the context is `(A,B)`, which the model has learned
is followed by `C`. But `C` is also the least-recently-used cached key, so plain
LRU would evict `C` — right before it is about to be requested again. The Markov
score rescues it: `score(C) = 0 + 2·0.5 = 1.0`, while the unpredicted `D` scores
`0.33` and is evicted instead.
