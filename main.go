package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"
)

// shutdownGrace is how long running transfers may go on after Ctrl+C.
const shutdownGrace = 10 * time.Second

func main() {
	// "localhost" means only programs on this computer can connect. A bare
	// ":8080" would listen on every network interface, so anyone on the same
	// Wi-Fi could reach the server, and Windows may show a firewall prompt.
	addr := flag.String("addr", "localhost:8080", "address to listen on")
	flag.Parse()

	// ctx is cancelled when you press Ctrl+C. Without this, Ctrl+C would kill
	// the program at once, in the middle of any transfer.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	server := &http.Server{
		Addr:    *addr,
		Handler: routes(newRelay(ctx.Done())),

		// A client gets this long to send its request headers. There is no such
		// limit for the body, because a large file may take hours.
		ReadHeaderTimeout: 10 * time.Second,
	}

	// ListenAndServe blocks for as long as the server runs. "go" runs it in a
	// goroutine, at the same time as the code below, so main is free to wait
	// for Ctrl+C. The channel brings back the error if the server cannot run.
	serverFailed := make(chan error, 1)
	go func() {
		serverFailed <- server.ListenAndServe()
	}()
	log.Printf("starting on http://%s (press Ctrl+C to stop)", *addr)

	select {
	case err := <-serverFailed: // for example, the port is already in use
		log.Fatal(err)
	case <-ctx.Done():
	}

	log.Printf("stopping, running transfers have %s to finish", shutdownGrace)
	stop() // from now on, a second Ctrl+C kills the program at once

	// Shutdown accepts no new connections and waits for running requests.
	// Close then cuts off any that are still not done.
	graceCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := server.Shutdown(graceCtx); err != nil {
		log.Printf("cutting off unfinished transfers: %v", err)
		server.Close()
	}
}

// routes connects each URL to the function that handles it. It is separate from
// main so that the tests can use exactly the same routes.
func routes(rl *relay) http.Handler {
	mux := http.NewServeMux()

	// The web pages (pages.go). A pattern that ends in "/" matches every path
	// below it, so "GET /" would answer any unknown address with the send page.
	// {$} means "the path ends here": only the bare "/" matches.
	mux.HandleFunc("GET /{$}", handleSendPage)
	mux.HandleFunc("GET /r/{id}", rl.handleReceivePage)
	mux.HandleFunc("GET /status/{id}", rl.handleStatus)
	mux.HandleFunc("GET /static/{file}", handleStatic)

	// The file itself (relay.go).
	mux.HandleFunc("PUT /send/{id}", rl.handleSend)
	mux.HandleFunc("GET /d/{id}", rl.handleReceive)

	mux.HandleFunc("GET /hello/{name}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hi %s\n", r.PathValue("name"))
	})
	return mux
}
