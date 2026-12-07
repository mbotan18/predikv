# predikv

Redis-inspired, but with a Markov chain algorithm replacing the standard LRU/LSI cache eviction policy: It remembers the order of access for the keys and holds on to the ones it thinks it will need to use next, instead of the ones it has used most recently or frequently.
```
$ redis-cli -p 6380 SET user:42 alice
OK
$ redis-cli -p 6380 GET user:42
"alice"
```

**Why it’s interesting.** Traditional caches evict based on recency (LRU) or frequency (LFU) — there’s no idea about *what happens next*. predikv predicts the cache access stream using a second-order Markov chain (`P(next key | last two keys)`), which is used to prioritize eviction of keys with lower predictions for future access. On sequential/looping access patterns — which are pathologically awful for LRU — this is an improvement of ~6.5× compared to the LRU baseline (see [Benchmarks](#benchmarks)). It’s essentially a direct re-purposing of the n-gram transition matrix technique from my text generation dissertation: there the tokens were words and the prediction was of the next word.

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

A sequence of accesses can be viewed as `A B C A B C D...` . The idea of a **Markov chain** is to predict the next "word" based on some previous words. The policy predikv uses the **second-order** Markov chain — it depends on the **last two** keys and  counts (online) how often each key appears after each such combination. If you just  
accessed `A` followed by `B`, it can tell you "`C` almost always comes next".

In case of overflow and eviction, the key selection criterion for predikv is to evaluate how **soon** the algorithm expects the access to it (by traversing the path predicted by the model for a few accesses ahead) and mix it with simple recency. Therefore, it *retains* a key that is going to be needed shortly even if it happens to be the oldest one.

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

- **Sequential** (repeated loop over the key space): this is the worst-case scenario for LRU, as it always evicts the key it is going to use next, hence staying around  0-10%. Markov predicts the key sequence that comes next and keeps them, thus performing ~**6.5× better than LRU** when having a spacious cache (62% vs 10%). The more space is available, the better it performs since it requires enough space to store the sequence before predicting the next one. Under memory pressure (10-50%), it cannot start itself and remains close to LRU. LFU also performs **well in this scenario** since a uniformly distributed sequence matches its behavior; hence, Markov outperforms LRU but not LFU.
- **Uniform** distribution has nothing to learn about, so Markov equals LRU *on the digits*. This is the explicit "it **shouldn't** win here" case — an unfair benchmark wouldn't have made sense otherwise.
- **Zipfian** (hot keys, but unordered) is where LFU shines, with Markov lacking a sequence and following LRU.
- **Latency:** Markov is slower (µs versus ~100ns) — it does something useful, while others just sit there. It's the hit-rate that matters for cache performance; latency is given out of fairness.
## Design decisions and trade-offs

**Locking:** Single `sync.Mutex` (not `RWMutex`, not sharded map). Every `GET` modifies the shared state, so even in case of `RWMutex`, the advantage of multiple concurrent readers does not come into picture. Eviction **AND** Prediction are done **GLOBALLY**, that means across all the keys. Using a sharded map will disrupt the LRU order and Markov sequence for access. What it means is that every operation will serialize on this single lock and hence the limit of contention becomes this single lock only. Next step in documentation is to shard value map but keep single global lock for access log.

**BufferedReader is used by RESP parsers, not `bufio.Scanner`.** In RESP framing, the bulk string is represented by length-prefixed (`$3\r\n`) data, where those many bytes could be binary-safe data, including `\r\n`. `Scanner`, designed for lines, will split at the wrong boundary. TCP does not guarantee message boundaries; a single call to `Read()` can return part of one message or more than one message. By wrapping the connection in a `bufio.Reader`, the parser can request logical chunks (`ReadString()`, `io.ReadFull()`), getting data from the underlying socket as needed.

**Second-order Markov chain** (context = previous two keys). Not first-order or higher order. It is the goldilocks model, capturing real-world structure (`A→B→C`), which a first-order chain can’t, without the “data explosion” problem of third-order chains and above, wherein most contexts will never be seen again.

Laplace (Add-One) Smoothing With Back-off. “Count/Total” raw estimate gives *zero probability* to all unknown transitions — overly confident from sparse data and easily broken. Add-one: `(count+1)/(total+V)` leaves a small part for the unknowns; no transition can be impossible; unknown two-key transitions are backed-off to one-key, to a uniform distribution.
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

It has two properties that make the algorithm robust: first, the **most recently used key is never considered**, since otherwise LRU’s core property would be violated; second, recency **is always preserved**, since never predicting anything would degrade the policy into pure LRU in case of cold start and any unknown context, where `future` = 0 for all users. Why lookahead instead of just the **next key:** keeping track of just the next key will not allow maintaining even a *single run of future keys*, making the whole policy degenerate into LRU as soon as more than one future key is evicted.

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

In scope: a concurrent RESP2 subset (GET / SET / DEL / PING), online Markov learning, eviction prediction, and a reproducible benchmark. Not in scope (focused portfolio project, not a redis clone): persistence, sharding, full RESP3, and auth/TLS.
