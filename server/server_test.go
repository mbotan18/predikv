package server

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"predikv/eviction"
)

// TestEndToEnd exercises the full stack — TCP + RESP parsing + store +
// RESP replies — the same way redis-cli would, but without needing redis-cli
// installed. It mechanically checks every Milestone 1 acceptance criterion.
//
// Because Milestone 1 is single-threaded (one connection served at a time),
// the test drives all commands over ONE connection, which is exactly the
// supported usage at this stage.
func TestEndToEnd(t *testing.T) {
	// Bind an OS-chosen free port on loopback only.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := New("", 0, eviction.NewLRU()) // addr unused; we pass our own listener to Serve. 0 == unbounded.
	// Run the blocking accept loop in the background for the test's duration.
	go srv.Serve(ln)

	// Connect a client to the address the OS assigned.
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// A safety net so a bug can't hang the test suite forever.
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)

	// send writes a command as a RESP array of bulk strings, exactly like a
	// real client, then returns the server's raw reply line(s).
	send := func(parts ...string) string {
		var b strings.Builder
		b.WriteString("*")
		b.WriteString(itoa(len(parts)))
		b.WriteString("\r\n")
		for _, p := range parts {
			b.WriteString("$")
			b.WriteString(itoa(len(p)))
			b.WriteString("\r\n")
			b.WriteString(p)
			b.WriteString("\r\n")
		}
		if _, err := conn.Write([]byte(b.String())); err != nil {
			t.Fatalf("write: %v", err)
		}
		return readReply(t, r)
	}

	// Criterion: SET foo bar -> OK
	if got := send("SET", "foo", "bar"); got != "+OK\r\n" {
		t.Fatalf("SET reply = %q; want +OK", got)
	}
	// Criterion: GET foo -> bar (bulk string)
	if got := send("GET", "foo"); got != "$3\r\nbar\r\n" {
		t.Fatalf("GET foo reply = %q; want bulk \"bar\"", got)
	}
	// Criterion: GET missing -> nil
	if got := send("GET", "missing"); got != "$-1\r\n" {
		t.Fatalf("GET missing reply = %q; want nil $-1", got)
	}
	// Criterion: DEL foo -> (integer) 1
	if got := send("DEL", "foo"); got != ":1\r\n" {
		t.Fatalf("DEL foo reply = %q; want :1", got)
	}
	// Criterion: GET foo after DEL -> nil
	if got := send("GET", "foo"); got != "$-1\r\n" {
		t.Fatalf("GET after DEL reply = %q; want nil $-1", got)
	}
	// DEL of an already-absent key -> (integer) 0
	if got := send("DEL", "foo"); got != ":0\r\n" {
		t.Fatalf("DEL absent reply = %q; want :0", got)
	}
}

// TestMalformedInputDoesNotCrash checks the criterion that bad input yields a
// RESP error and the server stays up to serve the next client.
func TestMalformedInputDoesNotCrash(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := New("", 0, eviction.NewLRU())
	go srv.Serve(ln)

	// Client 1 sends garbage that is not valid RESP.
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	// "*3\r\n" promises 3 elements, then we send a non-bulk element.
	if _, err := c1.Write([]byte("*1\r\n+notbulk\r\n")); err != nil {
		t.Fatalf("write c1: %v", err)
	}
	reply := readReply(t, bufio.NewReader(c1))
	if !strings.HasPrefix(reply, "-ERR") {
		t.Fatalf("malformed input reply = %q; want a -ERR error", reply)
	}
	c1.Close()

	// Client 2 must still be served normally: the server did not crash.
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial c2 (server likely crashed): %v", err)
	}
	defer c2.Close()
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c2.Write([]byte("*1\r\n$4\r\nPING\r\n")); err != nil {
		t.Fatalf("write c2: %v", err)
	}
	if got := readReply(t, bufio.NewReader(c2)); got != "+PONG\r\n" {
		t.Fatalf("PING after malformed input = %q; want +PONG (server should still be alive)", got)
	}
}

// TestEndToEndBothPolicies is Milestone 5's criterion 2: the server behaves
// correctly end-to-end under BOTH eviction policies. We run the same command
// battery — including a bounded-capacity eviction — against an lru-backed and a
// markov-backed server and require identical, correct RESP behaviour. (Which
// KEY gets evicted can differ between policies; that SET/GET/DEL all work and
// capacity is respected must not.)
func TestEndToEndBothPolicies(t *testing.T) {
	policies := map[string]func() eviction.EvictionPolicy{
		"lru":    func() eviction.EvictionPolicy { return eviction.NewLRU() },
		"markov": func() eviction.EvictionPolicy { return eviction.NewMarkovPolicy() },
	}

	for name, mk := range policies {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			srv := New("", 2, mk()) // capacity 2 so eviction actually fires
			go srv.Serve(ln)

			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			r := bufio.NewReader(conn)

			send := func(parts ...string) string {
				var b strings.Builder
				b.WriteString("*" + itoa(len(parts)) + "\r\n")
				for _, p := range parts {
					b.WriteString("$" + itoa(len(p)) + "\r\n" + p + "\r\n")
				}
				if _, err := conn.Write([]byte(b.String())); err != nil {
					t.Fatalf("write: %v", err)
				}
				return readReply(t, r)
			}

			// Core commands work regardless of policy.
			if got := send("SET", "k1", "v1"); got != "+OK\r\n" {
				t.Fatalf("[%s] SET reply = %q; want +OK", name, got)
			}
			if got := send("GET", "k1"); got != "$2\r\nv1\r\n" {
				t.Fatalf("[%s] GET k1 = %q; want bulk v1", name, got)
			}
			if got := send("PING"); got != "+PONG\r\n" {
				t.Fatalf("[%s] PING = %q; want +PONG", name, got)
			}

			// Insert enough distinct keys to force eviction (capacity 2).
			send("SET", "k2", "v2")
			send("SET", "k3", "v3") // now over capacity -> one key evicted

			// Exactly one of the three original keys should be gone; the store
			// must not exceed capacity. Count how many survive.
			survivors := 0
			for _, k := range []string{"k1", "k2", "k3"} {
				if send("GET", k) != "$-1\r\n" {
					survivors++
				}
			}
			if survivors != 2 {
				t.Fatalf("[%s] survivors = %d; want 2 (capacity respected)", name, survivors)
			}

			// DEL still works and reports the right count.
			// (k3 was the last inserted, so it is present under both policies.)
			if got := send("DEL", "k3"); got != ":1\r\n" {
				t.Fatalf("[%s] DEL k3 = %q; want :1", name, got)
			}
			if got := send("GET", "k3"); got != "$-1\r\n" {
				t.Fatalf("[%s] GET k3 after DEL = %q; want nil", name, got)
			}
		})
	}
}

// readReply reads exactly one RESP reply and returns its raw bytes as a string
// (including the framing) so tests can assert on the precise wire format.
func readReply(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	// For a bulk string ("$<n>\r\n<n bytes>\r\n") the first line is only the
	// header; read the payload line too so callers see the whole reply.
	if strings.HasPrefix(line, "$") && !strings.HasPrefix(line, "$-1") {
		payload, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read bulk payload: %v", err)
		}
		return line + payload
	}
	return line
}

// itoa is a tiny local integer-to-string helper so the test has no dependency
// on the protocol package it is indirectly exercising.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
