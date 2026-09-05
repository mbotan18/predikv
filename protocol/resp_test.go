package protocol

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestReadCommand is a table-driven test (the idiomatic Go style the spec
// asks for): each case is one input/expected pair, and one loop runs them all.
// Adding a new case is just adding a struct literal to the slice.
func TestReadCommand(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    []string
		wantErr bool
	}{
		{
			name:  "resp array SET",
			input: "*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n",
			want:  []string{"SET", "foo", "bar"},
		},
		{
			name:  "resp array GET",
			input: "*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n",
			want:  []string{"GET", "foo"},
		},
		{
			name:  "bulk value may contain spaces",
			input: "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$7\r\na b c d\r\n",
			want:  []string{"SET", "k", "a b c d"},
		},
		{
			name:  "empty bulk value is preserved",
			input: "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$0\r\n\r\n",
			want:  []string{"SET", "k", ""},
		},
		{
			name:  "inline command (manual/telnet path)",
			input: "SET foo bar\r\n",
			want:  []string{"SET", "foo", "bar"},
		},
		{
			name:    "wrong bulk length terminator",
			input:   "*1\r\n$3\r\nfoobar\r\n", // says 3 bytes but payload is 6
			wantErr: true,
		},
		{
			name:    "non-integer array count",
			input:   "*x\r\n",
			wantErr: true,
		},
		{
			name:    "element not a bulk string",
			input:   "*1\r\n+OK\r\n", // arrays of commands must be bulk strings
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := bufio.NewReader(strings.NewReader(tc.input))
			got, err := ReadCommand(r)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got none (parsed %v)", got)
				}
				// Parse failures should be classified as protocol errors so the
				// server knows to close the connection.
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("expected ErrProtocol, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !equalStrings(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReadCommandSplitAcrossReads proves the partial-read handling: the same
// command delivered as a stream is parsed identically regardless of how the
// bytes are chunked, because bufio refills from the reader as needed.
func TestReadCommandSplitAcrossReads(t *testing.T) {
	full := "*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n"
	// A reader that hands out one byte at a time is the most extreme
	// fragmentation possible — the worst case for a naive single-Read parser.
	// Pass a POINTER so the reader's position persists across Read calls.
	r := bufio.NewReader(&oneByteAtATime{s: full})
	got, err := ReadCommand(r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"SET", "foo", "bar"}
	if !equalStrings(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// oneByteAtATime is a test io.Reader that returns at most one byte per Read,
// simulating a TCP stream that fragments a command across many packets.
type oneByteAtATime struct {
	s   string
	pos int
}

// Pointer receiver so pos advances and is remembered between calls.
func (o *oneByteAtATime) Read(p []byte) (int, error) {
	if o.pos >= len(o.s) {
		return 0, io.EOF
	}
	p[0] = o.s[o.pos]
	o.pos++
	return 1, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
