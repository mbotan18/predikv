# `predikv` — Project Specification

**Purpose of this document:** this is a build spec for an AI coding agent (Claude Code / Codex) to work from, milestone by milestone. Feed it one milestone at a time — do not ask the agent to implement the whole thing in one pass. Each milestone has explicit acceptance criteria; do not move to the next milestone until the current one's criteria are verifiably met.

---

## 1. Project Overview

**Name:** `predikv`

**One-line description:** An in-memory key-value store in Go with a RESP-compatible protocol, using a Markov-chain-based predictive eviction policy instead of standard LRU/LFU.

**Core novelty (the USP):** Standard KV stores evict based on recency or frequency alone. `predikv` additionally models the *sequence* of key accesses as a second-order Markov chain — learning `P(next_key | key_t-1, key_t-2)` online — and uses this to (a) prefetch/warm keys predicted to be accessed next, and (b) weight eviction decisions toward keys with low predicted future access probability, not just old/rarely-used keys. This is a direct methodological reuse of n-gram transition-matrix modelling from a text-generation dissertation project, applied to a different domain (cache access prediction instead of language generation).

**Primary goal:** produce a working, benchmarked, well-documented systems project demonstrating: Go concurrency, network protocol implementation, applied probabilistic modelling, and empirical performance validation.

---

## 2. Goals and Non-Goals

### Goals
- Correct, concurrent TCP server speaking a RESP-compatible protocol (interoperable with `redis-cli`)
- Working Markov-chain access predictor, updated online as requests arrive
- A predictive eviction/prefetch policy that measurably outperforms plain LRU on workloads with sequential structure
- A reproducible benchmark harness with quantified results (hit rate, latency) comparing predictive vs LRU vs LFU
- Clean, well-commented code the author can explain line-by-line in an interview
- A README with architecture diagram, explanation of the Markov model, and benchmark results/graphs

### Non-Goals (explicitly out of scope — do not implement unless asked)
- Persistence to disk (AOF/RDB-style durability) — this is an in-memory-only demo
- Clustering / sharding across multiple nodes
- Full RESP3 protocol compliance — RESP2 subset (GET/SET/DEL) is sufficient
- Authentication / TLS
- Production-grade error recovery — basic error handling is fine, this is a portfolio project not a production service

---

## 3. Architecture

```
predikv/
├── go.mod
├── main.go                  # entrypoint: parses flags, starts server
├── server/
│   └── server.go             # TCP listener, connection handling, goroutine-per-connection
├── protocol/
│   └── resp.go                # RESP parsing/encoding (requests in, responses out)
├── store/
│   ├── store.go                # core map + locking, Get/Set/Del
│   └── store_test.go
├── eviction/
│   ├── lru.go                   # baseline LRU policy (for comparison)
│   ├── markov.go              # Markov chain predictor + predictive eviction policy
│   └── eviction_test.go
├── benchmark/
│   ├── workload.go            # synthetic workload generators (sequential vs random)
│   └── bench.go                 # benchmark runner comparing policies, outputs results
└── README.md
```

### Key design decisions to make explicit in code comments
- Why a second-order chain (context = last 2 keys) rather than first-order — trade-off between prediction accuracy and state-space size/memory overhead
- How ties/unseen key-pairs are handled in the transition matrix (e.g. fallback to first-order or uniform distribution — Laplace smoothing is worth implementing here, and is a great interview talking point since it mirrors n-gram smoothing techniques from the dissertation)
- Locking strategy: single mutex vs sharded map — pick one and justify it in comments

---

## 4. Milestones

### Milestone 1 — TCP server + basic protocol (single-threaded)
**Goal:** A TCP server that accepts one connection at a time and correctly handles `SET key value`, `GET key`, `DEL key` using RESP encoding, so `redis-cli -p <port>` can connect and issue these commands successfully.

**Tasks:**
1. Initialise `go.mod`, project structure as above.
2. Implement `protocol/resp.go`: parse incoming RESP arrays of bulk strings into command + args; encode responses (simple strings, bulk strings, errors, nil) back to RESP.
3. Implement `store/store.go`: a plain `map[string]string` with `Get`, `Set`, `Delete` methods. No locking needed yet (single-threaded).
4. Implement `server/server.go`: `net.Listen` on a configurable TCP port (flag, default `6380` to avoid clashing with real Redis), accept loop, read/parse/dispatch/respond per connection.
5. `main.go`: wire it together, accept a `-port` flag.

**Acceptance criteria:**
- `go run main.go -port 6380` starts the server without error.
- `redis-cli -p 6380 SET foo bar` returns `OK`.
- `redis-cli -p 6380 GET foo` returns `bar`.
- `redis-cli -p 6380 GET missing` returns `(nil)`.
- `redis-cli -p 6380 DEL foo` returns `(integer) 1`, and a subsequent `GET foo` returns `(nil)`.
- Malformed input does not crash the server — it returns a RESP error and the server keeps running.

**Explicitly ask the agent to comment:** what RESP is, why bulk strings vs simple strings matter, how the parser handles partial reads from the TCP stream (important — a single `Read()` call is not guaranteed to return a full command).

---

### Milestone 2 — Concurrency + baseline LRU eviction
**Goal:** Support multiple simultaneous clients safely, and add a size-bounded store with plain LRU eviction as the baseline to compare against later.

**Tasks:**
1. Change the accept loop to spawn a goroutine per connection.
2. Add synchronisation to `store/store.go` — decide and justify: single `sync.RWMutex` vs sharded map (N shards, each with its own mutex, keyed by hash). Document the trade-off in comments (contention vs complexity).
3. Implement `eviction/lru.go`: a max-size-bounded store; on insert past capacity, evict the least-recently-used key. A doubly-linked list + map is the standard approach — implement it, don't just fake it with timestamps and a linear scan (that wouldn't be a fair baseline).
4. Add a `-maxsize` flag to configure store capacity.

**Acceptance criteria:**
- Two `redis-cli` sessions can run concurrent `SET`/`GET` commands without data races (`go run -race main.go` shows no race warnings under concurrent load).
- With `-maxsize 3`, inserting 4 distinct keys evicts the least-recently-used one; verify with a test that accesses key A, then inserts B, C, D and confirms A survives (it was touched) but the correct victim is evicted per LRU semantics.
- Unit tests in `store_test.go` and `eviction_test.go` covering: concurrent access safety (run with `-race`), correct LRU eviction order.

---

### Milestone 3 — Access-sequence logging
**Goal:** Every GET/SET records the key into an access-sequence log so the Markov model has data to learn from.

**Tasks:**
1. Add an access logger: on every successful GET or SET, append the key to a rolling sequence (ring buffer or bounded slice — cap it, e.g. last 10,000 accesses, to bound memory).
2. Decide and document: is the sequence global (one stream across all clients) or per-connection? Recommendation: start global — simpler, and access order across all clients is the actual thing worth predicting for a shared cache. Note in the README why this decision was made.
3. Expose the sequence log to the eviction package (interface, not direct coupling — keep `store` and `eviction` decoupled via an interface so Milestone 5 can swap eviction policies cleanly).

**Acceptance criteria:**
- After a sequence of GET/SET calls, an internal function/test can retrieve the last N accessed keys in order.
- Test confirms the buffer correctly wraps/truncates at its configured cap rather than growing unbounded.

---

### Milestone 4 — Markov chain predictor
**Goal:** Build the second-order transition model and a "predict likely next key(s)" function, updated online as new accesses come in.

**Tasks:**
1. Implement `eviction/markov.go`: a transition table keyed by `(key_t-2, key_t-1) → map[key_t]count`. Update this table on every new access (using the access log from Milestone 3).
2. Implement `Predict(contextPair) []ScoredKey`: given the last two accessed keys, return candidate next keys ranked by transition probability (`count / total count for this context`).
3. Implement Laplace (add-one) smoothing for unseen context pairs, falling back to a first-order model (just `key_t-1 → key_t`) or uniform distribution if the second-order context has never been seen. Comment this thoroughly — it's a direct callback to n-gram smoothing from the dissertation and a strong interview talking point.
4. Write unit tests with a synthetic access sequence with known repeating structure (e.g. `A,B,C,A,B,C,A,B,D`) and assert the predictor correctly favours `C` after `A,B` given the training data, while also verifying smoothing kicks in sensibly for the unseen `B,D` context.

**Acceptance criteria:**
- Given a repeating pattern in test data, `Predict` returns the statistically correct top candidate with a probability that matches hand-calculated expected values.
- Smoothing behaviour verified explicitly in a test (unseen context does not return a zero-probability/crash, and behaves per the documented fallback rule).

---

### Milestone 5 — Predictive eviction/prefetch policy
**Goal:** Replace/augment the LRU policy from Milestone 2 with the Markov predictor: on each access, boost predicted-next keys' retention priority; when eviction is needed, prefer evicting keys with low predicted-future-access probability over the plain-LRU victim.

**Tasks:**
1. Define an `EvictionPolicy` interface (`OnAccess(key)`, `SelectVictim() key`) — both `lru.go` and `markov.go` implement it, selectable via a `-policy` flag (`lru` | `markov`) for clean A/B benchmarking in Milestone 6.
2. Implement the Markov-based policy: maintain a priority score per key combining recency (don't fully discard LRU signal — pure prediction with no recency fallback performs badly on cold-start/novel keys) and predicted-next-access probability. Document the exact scoring formula used in the README — this needs to be precisely explainable, not a black box.
3. On `SelectVictim`, choose the lowest-scored key currently in the store.

**Acceptance criteria:**
- Unit test: given a synthetic sequential access pattern, the Markov policy retains the "predictably-next" key under memory pressure where plain LRU would have evicted it (construct a specific scenario proving the two policies diverge and the Markov one makes the better choice for the given pattern).
- `-policy markov` and `-policy lru` both run correctly end-to-end via `redis-cli`.

---

### Milestone 6 — Benchmark harness
**Goal:** Quantify the improvement (or honestly report the lack thereof, on unsuitable workloads) of the predictive policy vs LRU vs LFU, on multiple workload types.

**Tasks:**
1. Implement `benchmark/workload.go`: generate synthetic request traces —
   - **Sequential/structured workload:** simulates session-like behaviour, e.g. users repeatedly walking key sequences `A→B→C`, `D→E→F`, with some noise
   - **Random/uniform workload:** i.i.d. random key access (a workload the Markov policy is *not* expected to beat LRU on — include this deliberately, a benchmark that only shows favourable cases is not credible)
   - **Zipfian workload:** realistic "some keys are hot" access pattern
2. Implement `benchmark/bench.go`: run each workload against each policy (LRU, LFU — implement a simple LFU too, just for a fuller comparison — and Markov), measure hit rate and average lookup latency, output results as a table and optionally a simple chart (text-based bar chart is fine, or output CSV for plotting elsewhere).
3. Run benchmarks at a few different store sizes (e.g. capacity = 10%, 25%, 50% of the working set) since eviction pressure changes with capacity.

**Acceptance criteria:**
- `go run benchmark/bench.go` (or equivalent CLI) runs all policy × workload × capacity combinations and prints a results table.
- Results honestly show the Markov policy winning on structured/sequential workloads and being roughly on par (not artificially better) on random workloads — this honesty is important, it's what makes the benchmark credible rather than cherry-picked.

---

### Milestone 7 — Documentation and polish
**Goal:** A README that stands on its own for a recruiter or interviewer skimming the repo.

**Tasks:**
1. Architecture diagram (ASCII or a simple image) showing server → protocol → store → eviction policy flow.
2. Plain-language explanation of the Markov eviction idea and its link to the dissertation project.
3. Benchmark results table/graph embedded directly in the README, with a one-paragraph honest interpretation (where it wins, where it doesn't, why).
4. Instructions to run locally: build, run server, run benchmark, connect via `redis-cli`.
5. A short "Design decisions and trade-offs" section covering: locking strategy, second-order vs higher-order chain, smoothing method, scoring formula for eviction.

**Acceptance criteria:**
- A person who has never seen the code can read the README and understand what the project does, why it's interesting, and how to run it, in under 5 minutes.

---

## 5. Testing Standards (apply throughout, not just at the end)
- Every package with logic beyond trivial glue code gets a `_test.go` file.
- Concurrency-sensitive code must be run with `go test -race` before a milestone is considered done.
- Prefer table-driven tests for the protocol parser and Markov predictor (multiple input/expected-output cases in a slice, looped over) — idiomatic Go and easy to extend.

## 6. Interview-Readiness Checklist (self-check before calling this project "done")
- [ ] Can explain what RESP is and why a naive `bufio.Scanner` line-read approach is insufficient for parsing it
- [ ] Can explain the locking strategy chosen and what would happen under high contention with the alternative approach
- [ ] Can explain Laplace smoothing and why it's needed (what breaks without it)
- [ ] Can explain the eviction scoring formula and defend the recency/prediction weighting chosen
- [ ] Can state the benchmark results from memory, including the case(s) where the novel policy does *not* win
- [ ] Can explain how this connects to the dissertation project in one sentence
