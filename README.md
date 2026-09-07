# predikv

An in-memory key-value store in Go that speaks the Redis wire protocol, but
replaces the usual LRU/LFU eviction with a **Markov-chain predictor**: it learns
the *sequence* in which keys are accessed and keeps the ones it expects to be
needed next, instead of just the most-recently or most-frequently used.

```
$ redis-cli -p 6380 SET user:42 alice
OK
$ redis-cli -p 6380 GET user:42
"alice"
```

**Why it's interesting.** Standard caches evict on recency (LRU) or frequency
(LFU) alone — they have no model of *what comes next*. predikv models the access
stream as a second-order Markov chain (learning `P(next key | last two keys)`)
and uses it to weight eviction toward keys with low predicted future access. On
sequential/looping workloads — where LRU is pathologically bad — this beats the
LRU baseline by ~6.5× (see [Benchmarks](#benchmarks)). It's a direct reuse of
the n-gram transition-matrix method from my text-generation dissertation:
there the tokens were words and the model predicted the next word; here the
tokens are cache keys and it predicts the next access.

---

## Architecture

A request flows down through four layers; every access also feeds an access log
that the Markov policy learns from.

```
  client (redis-cli, or any RESP client)
  +-----------------+        TCP / RESP bytes         predikv process
  |  SET foo bar    | ------------------------------> +-----------------------------+
  |  GET foo        | <------------------------------ |  server                     |
  +-----------------+        RESP replies             |  net.Listen; one goroutine  |
                                                       |  per connection             |
                                                       +--------------+--------------+
                                                                      | []string{cmd, args...}
                                                       +--------------v--------------+
                                                       |  protocol                   |
                                                       |  RESP2 parse (requests) &   |
                                                       |  encode (replies)           |
                                                       +--------------+--------------+
                                                                      | Get / Set / Delete
                                                       +--------------v--------------+
                                                       |  store                      |
                                                       |  map[string]string + Mutex  |
                                                       +----+-------------------+-----+
                                       OnAccess /           |                   | append(key)
                                       SelectVictim /       |                   v
                                       Remove               |          +----------------+
                                                            |          |  access log    |
                                                            v          |  (ring buffer) |
                                            +-----------------------+  +-------+--------+
                                            |  EvictionPolicy       |          |
                                            |    lru | lfu | markov |          | Recent(n)
                                            |    markov  <----------+----------+
                                            +-----------------------+   learns the sequence
```

- **`server`** — TCP listener, one goroutine per connection, command dispatch.
- **`protocol`** — RESP parsing/encoding (the Redis wire format).
- **`store`** — the concurrency-safe `map` plus the access log.
- **`eviction`** — the pluggable `EvictionPolicy` (LRU / LFU / Markov) and the
  Markov model itself.

## How the Markov eviction works (in plain language)

Think of key accesses as a sentence: `A B C A B C D ...`. A **Markov chain**
predicts the next "word" from the last few. predikv uses a **second-order**
chain — it conditions on the **last two keys** — and counts, online, how often
each key follows each pair. Given you just accessed `A` then `B`, it can say
"`C` almost always comes next."

When the cache is full and something must go, the policy scores each cached key
by **how soon it expects to need it** (walking the predicted path a few steps
ahead) blended with a bit of plain recency, and evicts the lowest. So it will
*keep* a key it's about to need even if that key is the oldest one present —
exactly the key LRU would have thrown away.

Two ideas are borrowed straight from n-gram language modelling (the dissertation
link):
- **Laplace (add-one) smoothing** so an unseen-but-plausible transition never
  gets probability zero.
- **Back-off**: if the two-key context has never been seen, fall back to the
  one-key context, then to a uniform guess.

## Quickstart

Requires Go 1.22+. From the repo root:

```bash
# build
go build -o predikv .

# run the server (port 6380 so it never clashes with a real Redis on 6379)
go run . -port 6380 -maxsize 1000 -policy markov
```

Flags: `-port` (default 6380), `-maxsize` (max keys before eviction; `0` =
unbounded), `-policy` = `lru` | `lfu` | `markov`.

Connect with the standard Redis CLI (predikv is wire-compatible):

```bash
redis-cli -p 6380 SET foo bar      # -> OK
redis-cli -p 6380 GET foo          # -> "bar"
redis-cli -p 6380 GET missing      # -> (nil)
redis-cli -p 6380 DEL foo          # -> (integer) 1
```

No `redis-cli`? The parser also accepts plain inline commands, so any raw TCP
tool works — e.g. pipe `SET foo bar\r\n` to the port with netcat or a
`System.Net.Sockets.TcpClient` one-liner in PowerShell.

Run the tests (the race detector needs CGO + a C toolchain):

```bash
go test ./...
go test -race ./...
```

Run the benchmark harness:

```bash
go run ./benchmark          # formatted table (below)
go run ./benchmark -csv     # CSV for plotting elsewhere
go run ./benchmark -h       # tunables: -keys -n -seed -chainlen -noise
```

## Benchmarks

`hit rate` = fraction of accesses already cached, at cache sizes of 10 / 50 / 90%
of the working set (120 keys, 50k accesses, seed 1):

| workload   | policy | 10%   | 50%    | 90%       |
|------------|--------|-------|--------|-----------|
| sequential | lru    | 0.9%  | 4.9%   | 9.6%      |
| sequential | lfu    | 9.0%  | 48.2%  | 85.8%     |
| sequential | markov | 1.4%  | 5.4%   | **62.3%** |
| uniform    | lru    | 10.1% | 50.0%  | 89.8%     |
| uniform    | lfu    | 10.0% | 50.1%  | 89.8%     |
| uniform    | markov | 10.1% | 50.0%  | 89.8%     |
| zipfian    | lru    | 56.9% | 88.7%  | 98.3%     |
| zipfian    | lfu    | 64.5% | 90.5%  | 98.5%     |
| zipfian    | markov | 56.9% | 88.7%  | 98.3%     |

**Honest interpretation — where it wins, where it doesn't, and why:**

- **Sequential** (a repeating loop over the key space) is LRU's *pathological*
  case: it keeps evicting the very key it is about to need, so it stays near
  0–10%. Markov predicts the run of upcoming keys and retains them, beating LRU
  by **~6.5×** at a roomy cache (62% vs 10%). Its edge grows with capacity: it
  can only hold the predicted run once enough of it fits, so under heavy pressure
  (10–50%) it can't bootstrap and stays close to LRU. LFU *also* does well here —
  a uniform-frequency loop happens to suit its frequency lock-in — so Markov
  clearly beats the **LRU baseline** on this workload, but not LFU.
- **Uniform** random access has no structure to learn, so Markov matches LRU *to
  the digit*. This is the deliberate "it should **not** win here" case — a
  benchmark that only showed favourable workloads wouldn't be credible.
- **Zipfian** (some keys hot, but no order) is LFU's home turf; Markov has no
  sequential signal to exploit and tracks LRU.
- **Latency:** Markov is slower (µs vs ~100s of ns) — its forward lookahead does
  real work the others don't. For a cache, hit rate is the metric that matters;
  latency is reported for honesty.

## Design decisions and trade-offs

**Locking: a single `sync.Mutex`** (not `RWMutex`, not a sharded map). Even a
`GET` mutates shared state — it updates the recency/eviction bookkeeping — so an
`RWMutex`'s concurrent-reader benefit never applies. And eviction *and*
prediction are **global** across all keys; a sharded map would fragment both the
LRU ordering and the Markov access sequence. The trade-off is that every
operation serialises on one lock, so under very high contention this lock is the
throughput ceiling; the documented next step would be sharding the value map
while keeping one global lock for the access log the predictor needs.

**RESP parsing uses a buffered reader, not `bufio.Scanner`.** RESP frames a
bulk string as a length prefix (`$3\r\n`) followed by exactly that many raw
bytes — which may themselves contain `\r\n`. A line-oriented `Scanner` would
split in the wrong place on binary-safe values. TCP also doesn't preserve
message boundaries, so a single `Read` may return half a command or one and a
half. Wrapping the connection in a `bufio.Reader` lets the parser ask for
logical units (`ReadString('\n')` for headers, `io.ReadFull` for the exact
payload length), refilling from the socket transparently.

**Second-order Markov chain** (context = last two keys), not first- or
higher-order. It's the bias/variance sweet spot: it captures real sequential
structure (`A→B→C`) that a first-order chain can't, without the `vocab^order`
state-space blow-up and data sparsity of third-order and beyond, where most
contexts are seen too rarely to estimate.

**Laplace (add-one) smoothing** with back-off. The raw estimate `count/total`
assigns probability *exactly zero* to any transition never seen — too confident
from limited data, and brittle. Add-one — `(count+1)/(total+V)` — reserves a
little mass for the unseen, so nothing is impossible; unseen two-key contexts
back off to the one-key model, then to a uniform floor.

**Eviction scoring formula.** When full, the Markov policy evicts the
lowest-scoring cached key:

```
score(k) = future(k) + β · recency(k)
```

- **`future(k)`** (primary) — walk the most-likely predicted path forward up to
  `horizon` steps; a key first reached at step *s* scores `pathDecay^s` (sooner
  = higher), 0 if not on the path. The walk stops the moment the model isn't
  confident (top probability `< minConfidence`), which keeps it from acting on
  noise and bounds its cost.
- **`recency(k)` ∈ [0, 1]** (secondary) — normalized last-access time; the
  retained LRU signal.
- Constants (in `eviction/markov_policy.go`): `β = 0.25`, `horizon = 96`,
  `pathDecay = 0.9`, `minConfidence = 0.4`.

Two rules make it robust: the **most-recently-used key is never a candidate**
(evicting what you just touched would break LRU's basic guarantee), and
**recency is always kept** — never predict-only — so on cold start or an unknown
context (where `future` is 0 for everyone) the policy degrades gracefully to
plain LRU. *Why a lookahead and not just the single next key:* retaining only
the immediate next key can't hold a whole *run* of upcoming keys, so it collapses
to LRU as soon as more than one upcoming key has been evicted — which is exactly
what the benchmark showed before the horizon was added.

Worked example: after `A B C A B C D A B`, the lookahead from context `(A,B)`
walks the learned cycle `→C→A→B…`, giving `future(C)=1.0, future(A)=0.9`, while
the one-off `D` gets `future(D)=0`. With recency `C=0, A=0.667, D=0.333`:
`score(C)=1.0`, `score(A)=1.07`, `score(D)=0.083` → **`D` is evicted and `C` is
retained**, even though `C` is the least-recently-used key that plain LRU would
have thrown away right before it is needed again.

## Project layout

```
main.go            entrypoint: -port / -maxsize / -policy flags
protocol/          RESP request parsing (resp.go) + reply encoding (reply.go)
store/             concurrency-safe map + Get/Set/Delete; access-sequence log
eviction/          EvictionPolicy interface; LRU, LFU, Markov model + policy
server/            TCP listener, goroutine-per-connection, command dispatch
benchmark/         synthetic workloads + policy comparison harness
docs/spec.md       the full build specification
```

## Scope

In scope: a concurrent RESP2 subset (`GET`/`SET`/`DEL`/`PING`), online Markov
learning, predictive eviction, and a reproducible benchmark. Deliberately out of
scope (it's a focused portfolio project, not a Redis replacement): persistence,
clustering/sharding, full RESP3, and auth/TLS.
