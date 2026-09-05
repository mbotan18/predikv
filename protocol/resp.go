// Package protocol implements the small subset of the RESP (REdis
// Serialization Protocol) that predikv needs to talk to real Redis clients
// such as redis-cli.
//
// WHAT IS RESP?
// RESP is the wire format Redis uses between clients and servers. It is a
// simple, line-oriented, binary-safe protocol where the first byte of every
// value declares its type:
//
//	+   Simple String   e.g. "+OK\r\n"
//	-   Error           e.g. "-ERR unknown command\r\n"
//	:   Integer         e.g. ":1\r\n"
//	$   Bulk String     e.g. "$3\r\nbar\r\n"   ($-1\r\n means "nil")
//	*   Array           e.g. "*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n"
//
// Every value ends with CRLF ("\r\n"). A client sends a *command* as an ARRAY
// OF BULK STRINGS: element 0 is the command name, the rest are its arguments.
// So `SET foo bar` arrives on the wire as:
//
//	*3\r\n $3\r\nSET\r\n $3\r\nfoo\r\n $3\r\nbar\r\n   (spaces added for clarity)
//
// WHY BULK STRINGS AND NOT SIMPLE STRINGS FOR ARGUMENTS?
// A "simple string" (+...) is terminated by the CRLF and therefore CANNOT
// itself contain a CRLF or arbitrary binary data. A "bulk string" ($...) is
// length-prefixed: the "$3" tells us to read exactly 3 more bytes regardless
// of what they are, so values may contain spaces, newlines, or raw binary.
// Redis keys and values are binary-safe, so client arguments must be bulk
// strings. Simple strings are only used by the SERVER for short, known
// status replies like "+OK".
package protocol

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ErrProtocol signals that the bytes on the wire were not valid RESP (or not
// valid inline input). The stream framing is now untrustworthy, so the caller
// should reply with an error AND close the connection rather than trying to
// resynchronise mid-stream.
var ErrProtocol = errors.New("protocol error")

// maxBulkLen caps the declared length of a single bulk string. Without a cap,
// a malicious or buggy client could send "$1000000000\r\n" and make us try to
// allocate a gigabyte before a single real byte arrives. Redis defaults to
// 512MB; we pick a far smaller value appropriate for a portfolio demo.
const maxBulkLen = 64 * 1024 * 1024 // 64 MiB

// maxArrayLen caps how many elements a command array may declare, for the same
// denial-of-service reason as maxBulkLen.
const maxArrayLen = 1024 * 1024

// ReadCommand reads exactly one client command from r and returns it as a
// slice of strings: index 0 is the command name, the rest are arguments.
//
// HANDLING PARTIAL READS (the crucial detail):
// TCP is a byte STREAM, not a message protocol. A single call to the
// underlying net.Conn.Read() is NOT guaranteed to return one whole command —
// it may return half a command, or one-and-a-half commands, depending on how
// the network split the bytes into packets. If we naively did one Read() and
// parsed it, we would corrupt or drop data under real load.
//
// The fix is to wrap the connection in a *bufio.Reader (done by the caller).
// bufio maintains an internal buffer and lets us ask for logical units:
//   - ReadString('\n') keeps reading (blocking, refilling from the socket as
//     needed) until it has a full line, no matter how many TCP packets that
//     spans.
//   - io.ReadFull reads EXACTLY the number of bytes we ask for (the bulk
//     length), again refilling from the socket transparently.
// So bufio turns the raw stream into the framed messages RESP describes, and
// the partial-read problem is handled for us at this boundary.
func ReadCommand(r *bufio.Reader) ([]string, error) {
	// Peek at the first byte to decide the format. Peek does not consume the
	// byte, so whichever branch we take can still read it itself.
	prefix, err := r.Peek(1)
	if err != nil {
		// io.EOF here means the client closed the connection cleanly with no
		// partial command pending — the caller treats that as "done".
		return nil, err
	}

	// If the command does not start with '*', it is an INLINE command: a plain
	// line like "SET foo bar\r\n" that a human typed into telnet/netcat. Real
	// Redis supports this too. We handle it so the server can be tested by hand
	// without redis-cli, and split it on whitespace.
	if prefix[0] != '*' {
		return readInlineCommand(r)
	}

	// Otherwise it is a proper RESP array of bulk strings (what redis-cli
	// sends). Read the "*<count>\r\n" header line.
	count, err := readIntLine(r, '*')
	if err != nil {
		return nil, err
	}
	if count <= 0 {
		// "*0" or a negative count is not a usable command. Treat empty arrays
		// as "no command" so the caller can just loop and read the next one.
		return nil, ErrProtocol
	}
	if count > maxArrayLen {
		return nil, fmt.Errorf("%w: array too long", ErrProtocol)
	}

	// Read each of the <count> elements. Every element MUST be a bulk string,
	// because that is how Redis frames command names and arguments.
	args := make([]string, 0, count)
	for i := 0; i < count; i++ {
		s, err := readBulkString(r)
		if err != nil {
			return nil, err
		}
		args = append(args, s)
	}
	return args, nil
}

// readInlineCommand reads one whitespace-separated line as a command. This is
// the convenience path for manual testing; redis-cli never uses it.
func readInlineCommand(r *bufio.Reader) ([]string, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, err
	}
	// strings.Fields splits on runs of whitespace and discards empties, so
	// "  SET   foo bar " becomes ["SET","foo","bar"].
	fields := strings.Fields(line)
	if len(fields) == 0 {
		// A blank line is not an error; report an empty command so the caller
		// can simply prompt for the next one.
		return []string{}, nil
	}
	return fields, nil
}

// readBulkString reads one "$<len>\r\n<len bytes>\r\n" bulk string.
func readBulkString(r *bufio.Reader) (string, error) {
	length, err := readIntLine(r, '$')
	if err != nil {
		return "", err
	}
	if length < 0 {
		// "$-1" is the RESP nil. A client should never send nil as an argument,
		// so we reject it as a protocol error rather than inventing a value.
		return "", fmt.Errorf("%w: nil bulk string in request", ErrProtocol)
	}
	if length > maxBulkLen {
		return "", fmt.Errorf("%w: bulk string too long", ErrProtocol)
	}

	// Read EXACTLY length bytes for the payload, then the trailing CRLF.
	// io.ReadFull loops internally until it has all length bytes or errors, so
	// it copes with the payload being split across multiple TCP packets.
	buf := make([]byte, length+2) // +2 for the terminating \r\n
	if _, err := io.ReadFull(r, buf); err != nil {
		// A short read here means the client promised N bytes but the stream
		// ended early — the framing is broken.
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return "", fmt.Errorf("%w: unexpected end of bulk string", ErrProtocol)
		}
		return "", err
	}
	// Validate the trailing CRLF is where the length said it would be.
	if buf[length] != '\r' || buf[length+1] != '\n' {
		return "", fmt.Errorf("%w: bulk string not CRLF-terminated", ErrProtocol)
	}
	return string(buf[:length]), nil
}

// readIntLine reads a line that must start with the given type byte and whose
// remainder is an integer, e.g. readIntLine(r, '*') on "*3\r\n" returns 3.
func readIntLine(r *bufio.Reader, wantPrefix byte) (int, error) {
	line, err := readLine(r)
	if err != nil {
		return 0, err
	}
	if len(line) == 0 || line[0] != wantPrefix {
		return 0, fmt.Errorf("%w: expected %q prefix", ErrProtocol, wantPrefix)
	}
	// strconv.Atoi turns the text after the prefix ("3") into the int 3.
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return 0, fmt.Errorf("%w: invalid length %q", ErrProtocol, line[1:])
	}
	return n, nil
}

// readLine reads up to and including the next '\n', then strips the trailing
// CRLF. Using ReadString('\n') (not a fixed-size Read) is what makes partial
// reads a non-issue: it blocks and refills from the socket until a full line
// has arrived.
func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		// If we got some bytes before EOF, the client sent a partial line and
		// vanished — that is a broken frame, not a clean close.
		if err == io.EOF && len(line) > 0 {
			return "", fmt.Errorf("%w: truncated line", ErrProtocol)
		}
		return "", err
	}
	// Trim the trailing "\r\n" (or lone "\n" for lenient inline input).
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	return line, nil
}
