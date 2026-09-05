# predikv

An in-memory key-value store in Go with a RESP-compatible protocol, using a
Markov-chain-based predictive eviction policy instead of standard LRU/LFU.

> **Status:** work in progress, built milestone by milestone.
> The full build spec lives in [`docs/spec.md`](docs/spec.md).
> This README is a placeholder — the complete architecture write-up, Markov
> explanation, and benchmark results are Milestone 7.

## Milestone 1 (done): TCP server + basic RESP protocol (single-threaded)

A single-threaded TCP server speaking a subset of RESP (the Redis wire
protocol), supporting `SET`, `GET`, `DEL` (plus `PING`).

### Run it

```
go run . -port 6380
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
main.go            entrypoint: -port flag, starts the server
protocol/          RESP request parsing (resp.go) and reply encoding (reply.go)
store/             in-memory map + Get/Set/Delete
server/            TCP listener, connection handling, command dispatch
docs/spec.md       the full build specification
```
