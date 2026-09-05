// Command predikv starts the in-memory key-value server.
//
// Milestone 1: a single-threaded TCP server speaking a RESP-compatible
// protocol, so `redis-cli -p <port>` can issue SET / GET / DEL.
package main

import (
	"flag"
	"fmt"
	"log"

	"predikv/server"
)

func main() {
	// Default to 6380 (one above Redis's usual 6379) so predikv never clashes
	// with a real Redis instance running on the same machine.
	port := flag.Int("port", 6380, "TCP port to listen on")
	flag.Parse()

	// Bind on all interfaces at the chosen port. fmt.Sprintf(":%d", port)
	// yields e.g. ":6380", which net.Listen reads as "any address, port 6380".
	addr := fmt.Sprintf(":%d", *port)

	srv := server.New(addr)

	// ListenAndServe blocks until a fatal error. log.Fatal prints it and exits
	// with a non-zero status.
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("predikv: %v", err)
	}
}
