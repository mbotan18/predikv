package protocol

import (
	"bufio"
	"strconv"
)

// This file encodes the SERVER's replies back into RESP. Each function writes
// directly to the connection's buffered writer. The caller is responsible for
// calling w.Flush() once per command so the bytes actually leave our process
// (bufio buffers writes until told to flush, which lets us build a reply from
// several small writes without a syscall per write).

// WriteSimpleString writes a "+<s>\r\n" reply. Used only for short, fixed
// status words the server controls (e.g. "OK", "PONG"). It must not contain
// CRLF — that is exactly why arbitrary values are sent as bulk strings, not
// simple strings.
func WriteSimpleString(w *bufio.Writer, s string) error {
	if err := w.WriteByte('+'); err != nil {
		return err
	}
	if _, err := w.WriteString(s); err != nil {
		return err
	}
	_, err := w.WriteString("\r\n")
	return err
}

// WriteError writes a "-<msg>\r\n" error reply. redis-cli prints this as
// "(error) <msg>". By convention the message starts with an uppercase error
// code such as "ERR" or "WRONGTYPE".
func WriteError(w *bufio.Writer, msg string) error {
	if err := w.WriteByte('-'); err != nil {
		return err
	}
	if _, err := w.WriteString(msg); err != nil {
		return err
	}
	_, err := w.WriteString("\r\n")
	return err
}

// WriteBulkString writes a length-prefixed "$<len>\r\n<value>\r\n" reply. This
// is how we return stored values (e.g. from GET), because values are
// binary-safe and may contain any bytes.
func WriteBulkString(w *bufio.Writer, s string) error {
	// Write the "$<len>\r\n" header. strconv.Itoa turns the byte length into
	// its decimal text form.
	if err := w.WriteByte('$'); err != nil {
		return err
	}
	if _, err := w.WriteString(strconv.Itoa(len(s))); err != nil {
		return err
	}
	if _, err := w.WriteString("\r\n"); err != nil {
		return err
	}
	// Then the raw payload and its own trailing CRLF.
	if _, err := w.WriteString(s); err != nil {
		return err
	}
	_, err := w.WriteString("\r\n")
	return err
}

// WriteNil writes the RESP nil bulk string "$-1\r\n". redis-cli prints this as
// "(nil)". We use it for GET on a missing key: a length of -1 is distinct from
// a present-but-empty value ("$0\r\n\r\n"), so the client can tell "no such
// key" apart from "the value is the empty string".
func WriteNil(w *bufio.Writer) error {
	_, err := w.WriteString("$-1\r\n")
	return err
}

// WriteInteger writes a ":<n>\r\n" integer reply. redis-cli prints this as
// "(integer) <n>". Used by DEL to report how many keys were removed.
func WriteInteger(w *bufio.Writer, n int) error {
	if err := w.WriteByte(':'); err != nil {
		return err
	}
	if _, err := w.WriteString(strconv.Itoa(n)); err != nil {
		return err
	}
	_, err := w.WriteString("\r\n")
	return err
}
