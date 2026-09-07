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
- **Milestone 6 (done):** a benchmark harness (`benchmark/`) comparing LRU, LFU
  and Markov across sequential / uniform / Zipfian workloads at several cache
  sizes, reporting hit rate and latency. Results and interpretation below.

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
eviction/          EvictionPolicy interface; LRU, LFU, and Markov policies
server/            TCP listener, connection handling, command dispatch
benchmark/         synthetic workloads + policy comparison harness
docs/spec.md       the full build specification
```

## Benchmarks

Run `go run ./benchmark` (see flags with `-h`; `-csv` emits CSV). Below,
`hit rate` is the fraction of accesses already cached, at cache sizes of
10% / 50% / 90% of the working set (120 keys, 50k accesses, seed 1):

| workload   | policy | 10%   | 50%    | 90%    |
|------------|--------|-------|--------|--------|
| sequential | lru    | 0.9%  | 4.9%   | 9.6%   |
| sequential | lfu    | 9.0%  | 48.2%  | 85.8%  |
| sequential | markov | 1.4%  | 5.4%   | **62.3%** |
| uniform    | lru    | 10.1% | 50.0%  | 89.8%  |
| uniform    | lfu    | 10.0% | 50.1%  | 89.8%  |
| uniform    | markov | 10.1% | 50.0%  | 89.8%  |
| zipfian    | lru    | 56.9% | 88.7%  | 98.3%  |
| zipfian    | lfu    | 64.5% | 90.5%  | 98.5%  |
| zipfian    | markov | 56.9% | 88.7%  | 98.3%  |

**Honest interpretation.**
- **Sequential** (repeated loop over the key space) is LRU's pathological
  case: it keeps evicting the very key it is about to need, so it stays near
  0–10%. The Markov policy predicts the run of upcoming keys and retains them,
  beating LRU by **~6.5×** at a roomy cache (62% vs 10%). Its edge grows with
  capacity, because it can only retain the predicted keys once enough of them
  fit; under heavy pressure (10–50%) it can't bootstrap that set and stays close
  to LRU. LFU also does well here — a uniform-frequency loop happens to suit its
  frequency lock-in — so on this workload Markov clearly beats the LRU baseline
  but not LFU.
- **Uniform** random access has no structure to learn, so the Markov policy
  matches LRU exactly (to the digit) — the confidence gate stops it acting on
  noise. This is the deliberate "it should NOT win here" case.
- **Zipfian** (some keys hot, but no order) is LFU's home turf; Markov has no
  sequential signal to exploit and tracks LRU.
- **Latency:** Markov is slower (single-digit to tens of µs vs ~100s of ns) —
  its forward lookahead does real work the others don't. Hit rate is the metric
  that matters for a cache; latency is reported for honesty.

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
lowest. For a key *k*:

```
score(k) = future(k) + β · recency(k)
```

- **future(k) ≥ 0** — the *primary* signal. Starting from the last two accessed
  keys, we walk the most-likely predicted path forward up to `horizon` steps
  (following the single top continuation each step, stopping as soon as the
  model isn't confident, i.e. the top probability drops below `minConfidence`).
  A key first reached at step *s* scores `pathDecay^s` — so the sooner a key is
  expected, the higher its score; keys not on the predicted path score 0.
- **recency(k) ∈ [0, 1]** — the key's last-access time normalized across cached
  keys (0 = oldest, 1 = newest): the LRU signal, retained as a *secondary* term.
- **β** — recency weight (default **0.25**); `horizon` = 96, `pathDecay` = 0.9,
  `minConfidence` = 0.4. All are documented constants in `eviction/markov_policy.go`.

Why a *lookahead* and not just the single next key: retaining only the immediate
next key can't keep a whole *run* of upcoming keys resident, so it collapses to
LRU as soon as more than one upcoming key has been evicted. Walking the path a
few steps ahead lets the policy hold the block it is about to need — which is
what actually beats LRU on loops.

Two rules keep it robust:

1. **The most-recently-used key is never a candidate** — evicting the key you
   just touched would break the basic LRU guarantee, so it is excluded.
2. **Recency is always kept** (never prediction-only). On cold start, and for any
   context the model can't predict confidently, the lookahead stops immediately
   and `future(k)` is 0 for everyone — so recency decides and the policy degrades
   gracefully to plain LRU exactly when prediction has nothing to say.

Worked example: after `A B C A B C D A B`, the lookahead from context `(A,B)`
walks the learned cycle `→C→A→B…`, giving `future(C)=1.0, future(A)=0.9`, while
the one-off `D` gets `future(D)=0`. With `β=0.25` and recency `C=0, A=0.667,
D=0.333`: `score(C)=1.0`, `score(A)=1.07`, `score(D)=0.083` → **D is evicted and
C is retained**, even though `C` is the least-recently-used key that plain LRU
would have thrown away right before it is needed again.
