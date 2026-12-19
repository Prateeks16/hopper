package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownGrace is how long running transfers may go on after a stop signal.
const shutdownGrace = 10 * time.Second

func main() {
	// "localhost" means only programs on this computer can connect. A bare
	// ":8080" would listen on every network interface, so anyone on the same
	// Wi-Fi could reach the server, and Windows may show a firewall prompt.
	addr := flag.String("addr", "localhost:8080", "address to listen on")
	idle := flag.Duration("idle", defaultIdle, "maximum wait for progress during a file copy")
	resumeWait := flag.Duration("resume-wait", defaultResumeWait, "maximum wait for a paused transfer to resume")
	maxTransfers := flag.Int("max-transfers", defaultMaxTransfers, "maximum number of waiting, running and paused transfers")
	maxTransfersPerIP := flag.Int("max-transfers-per-ip", defaultMaxTransfersPerIP, "maximum number of waiting, running and paused transfers per client IP")
	maxFileSize := flag.Int64("max-file-size", 0, "maximum file size in bytes (0 means no limit)")
	trustProxy := flag.Bool("trust-proxy", false, "use the client IP supplied by a reverse proxy on loopback")
	stateFile := flag.String("state-file", "", "file for remembering used links across restarts")
	flag.Parse()
	if *idle <= 0 || *resumeWait <= 0 || *maxTransfers <= 0 || *maxTransfersPerIP <= 0 || *maxFileSize < 0 {
		log.Fatal("-idle, -resume-wait, -max-transfers, and -max-transfers-per-ip must be positive; -max-file-size must be nonnegative")
	}

	// Ctrl+C sends an interrupt. systemd sends SIGTERM. Either one cancels
	// ctx so the server can shut down in the same way.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rl := newRelay(ctx.Done())
	if err := rl.loadUsedLinks(*stateFile); err != nil {
		log.Fatalf("used links: %v", err)
	}
	rl.idle = *idle
	rl.resumeWait = *resumeWait
	rl.maxTransfers = *maxTransfers
	rl.maxTransfersPerIP = *maxTransfersPerIP
	rl.maxFileSize = *maxFileSize
	rl.trustProxy = *trustProxy
	server := &http.Server{
		Addr:    *addr,
		Handler: routes(rl),

		// A client gets this long to send its request headers. There is no such
		// limit for the body, because a large file may take hours.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute, // between requests on a reused connection
		MaxHeaderBytes:    16 << 10,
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
	stop() // restore the usual behavior if another stop signal arrives

	// Shutdown accepts no new connections and waits for running requests.
	// Close then cuts off any that are still not done.
	graceCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	err := server.Shutdown(graceCtx)
	rl.saveStoppedTransfers()
	if err != nil {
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
	page := func(next http.HandlerFunc) http.HandlerFunc {
		return rl.pageLimit.wrap(rl.trustProxy, next)
	}
	mux.HandleFunc("GET /{$}", page(handleSendPage))
	mux.HandleFunc("GET /r/{id}", page(rl.handleReceivePage))
	// Each sender polls once a second. Keep those requests from spending
	// the allowance people need to open receiving pages or download files.
	mux.HandleFunc("GET /status/{id}", rl.statusLimit.wrap(rl.trustProxy, rl.handleStatus))
	mux.HandleFunc("GET /static/{file}", page(handleStatic))

	// The file itself (relay.go).
	mux.HandleFunc("PUT /send/{id}", rl.handleSend)
	mux.HandleFunc("GET /d/{id}", page(rl.handleReceive))
	mux.HandleFunc("GET /dl/{token}", page(handleDownloadWorker))

	mux.HandleFunc("GET /hello/{name}", page(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hi %s\n", r.PathValue("name"))
	}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintln(w, "ok")
	})
	return mux
}
