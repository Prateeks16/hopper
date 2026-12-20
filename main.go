// Hopper sends a file from one browser to another while both are open. The
// file passes through this program and is never saved on its disk.
//
// It runs in one of two modes:
//
//	hopper            home network: phones and laptops on the same Wi-Fi
//	hopper -internet  public server behind HTTPS (see deploy/DEPLOY.md)
//
// The relay package does the sending in both modes. The internet package adds
// what only a public server needs, and only -internet plugs it in.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"hopper/internet"
	"hopper/relay"
)

// shutdownGrace is how long running transfers may go on after a stop signal.
const shutdownGrace = 10 * time.Second

func main() {
	publicServer := flag.Bool("internet", false, "run as a public server: encrypt in the browser, limit each client, listen on localhost behind a proxy")
	addr := flag.String("addr", "", `address to listen on (default ":8080" on a home network, "localhost:8080" with -internet)`)
	idle := flag.Duration("idle", 2*time.Minute, "maximum wait for progress during a file copy")
	resumeWait := flag.Duration("resume-wait", 10*time.Minute, "maximum wait for a paused transfer to resume")
	maxTransfers := flag.Int("max-transfers", 20, "maximum number of waiting, running and paused transfers")
	maxFileSize := flag.Int64("max-file-size", 0, "maximum file size in bytes (0 means no limit)")
	// These three only matter for a public server.
	maxPerIP := flag.Int("max-transfers-per-ip", 5, "with -internet: maximum transfers at once per client IP")
	trustProxy := flag.Bool("trust-proxy", false, "with -internet: use the client IP supplied by a reverse proxy on loopback")
	stateFile := flag.String("state-file", "", "with -internet: file for remembering used links across restarts")
	flag.Parse()
	if *idle <= 0 || *resumeWait <= 0 || *maxTransfers <= 0 || *maxPerIP <= 0 || *maxFileSize < 0 {
		log.Fatal("-idle, -resume-wait, -max-transfers, and -max-transfers-per-ip must be positive; -max-file-size must be nonnegative")
	}
	if !*publicServer && (*trustProxy || *stateFile != "") {
		log.Fatal("-trust-proxy and -state-file only work together with -internet")
	}

	// Ctrl+C sends an interrupt. systemd sends SIGTERM. Either one cancels
	// ctx so the server can shut down in the same way.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := relay.Options{
		Idle:         *idle,
		ResumeWait:   *resumeWait,
		MaxTransfers: *maxTransfers,
		MaxFileSize:  *maxFileSize,
	}
	if *addr == "" {
		*addr = ":8080" // every network interface, so phones on the Wi-Fi can connect
		if *publicServer {
			// Only programs on this computer, such as the HTTPS proxy, can
			// connect. Visitors never reach Hopper directly.
			*addr = "localhost:8080"
		}
	}

	// Open the port before anything else, so that we know which port we got
	// and can put it in the links.
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err) // for example, the port is already in use
	}
	port := listener.Addr().(*net.TCPAddr).Port

	if *publicServer {
		opts.Encrypt = true
		opts.Guard = internet.NewLimits(*trustProxy)
		opts.MaxPerClient = *maxPerIP
		if *stateFile != "" {
			store, err := internet.OpenUsedLinks(*stateFile)
			if err != nil {
				log.Fatalf("used links: %v", err)
			}
			opts.Outcomes = store
		}
		log.Printf("public server on http://%s, waiting for the HTTPS proxy (press Ctrl+C to stop)", listener.Addr())
	} else {
		// With -addr localhost:8080 only this computer can connect, so a link
		// with the Wi-Fi address would lead nowhere.
		lanIP := wifiAddress()
		if listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
			lanIP = nil
		}
		if lanIP != nil {
			opts.LinkBase = fmt.Sprintf("http://%s:%d", lanIP, port)
			log.Printf("open %s on this computer, or on any phone or laptop on the same Wi-Fi", opts.LinkBase)
		} else {
			log.Printf("open http://localhost:%d on this computer (other devices cannot connect)", port)
		}
		log.Printf("(press Ctrl+C to stop)")
	}

	rl := relay.New(opts, ctx.Done())
	server := &http.Server{
		Handler: rl.Handler(),

		// A client gets this long to send its request headers. There is no such
		// limit for the body, because a large file may take hours.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute, // between requests on a reused connection
		MaxHeaderBytes:    16 << 10,
	}

	// Serve blocks for as long as the server runs. "go" runs it in a
	// goroutine, at the same time as the code below, so main is free to wait
	// for Ctrl+C. The channel brings back the error if the server cannot run.
	serverFailed := make(chan error, 1)
	go func() {
		serverFailed <- server.Serve(listener)
	}()

	select {
	case err := <-serverFailed:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
	}

	log.Printf("stopping, running transfers have %s to finish", shutdownGrace)
	stop() // restore the usual behavior if another stop signal arrives

	// Shutdown accepts no new connections and waits for running requests.
	// Close then cuts off any that are still not done.
	graceCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	err = server.Shutdown(graceCtx)
	rl.Stop()
	if err != nil {
		log.Printf("cutting off unfinished transfers: %v", err)
		server.Close()
	}
}

// wifiAddress finds this computer's address on the home network, such as
// 192.168.1.9, so that a phone can reach it.
//
// A computer can have several addresses: Wi-Fi, a cable, and virtual networks
// for WSL, Docker or a VPN. To pick the one that leads to the router, we ask
// the system which address it would send from to a public address. For UDP,
// Dial only looks up the route: no packet leaves the computer.
func wifiAddress() net.IP {
	conn, err := net.Dial("udp4", "192.0.2.1:9") // a documentation address, never used
	if err == nil {
		defer conn.Close()
		ip := conn.LocalAddr().(*net.UDPAddr).IP
		if ip.IsPrivate() {
			return ip
		}
	}

	// No route out, for example a Wi-Fi without internet. Take the first
	// private address instead.
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil && ipnet.IP.IsPrivate() {
			return ipnet.IP
		}
	}
	return nil
}
