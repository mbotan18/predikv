// Package server ties the network, protocol, and store layers together: it
// listens on a TCP port, reads RESP commands off each connection, dispatches
// them to the store, and writes RESP replies back.
package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"

	"predikv/eviction"
	"predikv/protocol"
	"predikv/store"
)

// Server owns the listening socket and the data store.
type Server struct {
	addr  string
	store *store.Store
}

// New builds a Server that will listen on addr (e.g. ":6380") with a store of
// the given capacity (0 == unbounded) using the given eviction policy. The
// store is created here so its lifetime matches the server's.
func New(addr string, capacity int, policy eviction.EvictionPolicy) *Server {
	return &Server{
		addr:  addr,
		store: store.New(capacity, policy),
	}
}

// ListenAndServe binds the TCP port and runs the accept loop until a fatal
// error. It blocks, so callers typically run it on the main goroutine.
func (s *Server) ListenAndServe() error {
	// net.Listen opens a TCP socket and starts the OS listening for inbound
	// connections. "tcp" lets the OS pick IPv4/IPv6 as appropriate.
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.addr, err)
	}
	return s.Serve(ln)
}

// Serve runs the accept loop on an already-created listener. Splitting this
// out of ListenAndServe (the same pattern net/http uses) lets tests bind
// "127.0.0.1:0" — port 0 tells the OS to pick any free port — and then read
// ln.Addr() to discover which one, avoiding hard-coded, collision-prone ports.
func (s *Server) Serve(ln net.Listener) error {
	defer ln.Close()
	log.Printf("predikv listening on %s", ln.Addr())

	// MILESTONE 2: one goroutine per connection. Accept returns as soon as a
	// client connects; we hand that connection to its own goroutine and loop
	// straight back to Accept the next one, so many clients are served
	// concurrently. Goroutines are extremely cheap (a few KB of stack that
	// grows on demand), so goroutine-per-connection scales to thousands of
	// clients — this is the idiomatic Go server model.
	//
	// Because those goroutines now share one store.Store, every store operation
	// is guarded by a mutex inside the store (see store.go). The `go` keyword
	// below is the single line that turns this from Milestone 1's
	// serve-one-at-a-time server into a concurrent one.
	for {
		conn, err := ln.Accept()
		if err != nil {
			// Accept can fail transiently; log and keep the server alive rather
			// than crashing the whole process.
			log.Printf("accept error: %v", err)
			continue
		}
		go s.handleConn(conn)
	}
}

// handleConn serves a single client connection until it closes or its stream
// becomes unparseable.
func (s *Server) handleConn(conn net.Conn) {
	// Always close the socket when we return, however we return.
	defer conn.Close()
	log.Printf("client connected: %s", conn.RemoteAddr())

	// Wrap the raw connection in buffered reader/writer. The reader is what
	// makes partial TCP reads a non-issue (see protocol.ReadCommand); the
	// writer lets us assemble a reply from several small writes and flush it in
	// one go.
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)

	for {
		// Read exactly one command (blocks until a full one arrives).
		args, err := protocol.ReadCommand(r)
		if err != nil {
			// io.EOF is a normal, clean disconnect — just stop serving this
			// client, no error reply needed.
			if errors.Is(err, io.EOF) {
				log.Printf("client disconnected: %s", conn.RemoteAddr())
				return
			}
			// A protocol error means the byte stream is no longer trustworthy:
			// we cannot know where the next command starts. Per the acceptance
			// criteria we must NOT crash — we reply with a RESP error and close
			// THIS connection, while the accept loop keeps the server running
			// for everyone else.
			_ = protocol.WriteError(w, "ERR "+err.Error())
			_ = w.Flush()
			return
		}

		// An empty command (e.g. a blank inline line) — nothing to do, wait for
		// the next one.
		if len(args) == 0 {
			continue
		}

		// Dispatch and write the reply. A command-level error (bad arg count,
		// unknown command) is reported but does NOT close the connection: the
		// framing is still intact, so the client may send more commands.
		s.dispatch(w, args)

		// Flush once per command so the client actually receives the reply.
		if err := w.Flush(); err != nil {
			log.Printf("write error to %s: %v", conn.RemoteAddr(), err)
			return
		}
	}
}

// dispatch routes one parsed command to its handler and writes the reply.
func (s *Server) dispatch(w *bufio.Writer, args []string) {
	// Command names are case-insensitive in Redis ("set", "SET", "Set" all
	// work), so upper-case the verb before matching.
	cmd := strings.ToUpper(args[0])

	switch cmd {
	case "PING":
		// PING with no argument replies +PONG; PING <msg> echoes <msg> back.
		// Handy for a quick "is the server alive?" check.
		if len(args) == 1 {
			_ = protocol.WriteSimpleString(w, "PONG")
		} else {
			_ = protocol.WriteBulkString(w, args[1])
		}

	case "SET":
		// SET requires exactly a key and a value.
		if len(args) != 3 {
			_ = protocol.WriteError(w, "ERR wrong number of arguments for 'set' command")
			return
		}
		s.store.Set(args[1], args[2])
		_ = protocol.WriteSimpleString(w, "OK")

	case "GET":
		if len(args) != 2 {
			_ = protocol.WriteError(w, "ERR wrong number of arguments for 'get' command")
			return
		}
		if val, ok := s.store.Get(args[1]); ok {
			_ = protocol.WriteBulkString(w, val)
		} else {
			// Missing key -> RESP nil, which redis-cli shows as (nil).
			_ = protocol.WriteNil(w)
		}

	case "DEL":
		// Real Redis DEL accepts multiple keys and returns how many existed.
		// We support that: it costs nothing and matches redis-cli's behaviour.
		if len(args) < 2 {
			_ = protocol.WriteError(w, "ERR wrong number of arguments for 'del' command")
			return
		}
		removed := 0
		for _, key := range args[1:] {
			if s.store.Delete(key) {
				removed++
			}
		}
		_ = protocol.WriteInteger(w, removed)

	case "COMMAND":
		// redis-cli's interactive mode sends "COMMAND DOCS" on startup to fetch
		// tab-completion metadata. We don't implement the command catalogue, so
		// reply with an empty array so the client starts cleanly instead of
		// seeing an error. "*0\r\n" is an empty RESP array.
		_, _ = w.WriteString("*0\r\n")

	default:
		// Unknown command: report it but keep the connection open.
		_ = protocol.WriteError(w, fmt.Sprintf("ERR unknown command '%s'", args[0]))
	}
}
