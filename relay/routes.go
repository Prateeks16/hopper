package relay

import (
	"fmt"
	"net/http"
)

// Handler connects each URL to the function that handles it. main serves it,
// and the tests use exactly the same routes.
func (rl *Relay) Handler() http.Handler {
	mux := http.NewServeMux()

	// The web pages (pages.go). A pattern that ends in "/" matches every path
	// below it, so "GET /" would answer any unknown address with the send page.
	// {$} means "the path ends here": only the bare "/" matches.
	page := func(next http.HandlerFunc) http.HandlerFunc {
		return rl.limited("page", next)
	}
	mux.HandleFunc("GET /{$}", page(rl.handleSendPage))
	mux.HandleFunc("GET /r/{id}", page(rl.handleReceivePage))
	// Each sender polls once a second. On a public server, keep those requests
	// from spending the allowance people need to open pages or download files.
	mux.HandleFunc("GET /status/{id}", rl.limited("status", rl.handleStatus))
	mux.HandleFunc("GET /static/{file}", page(handleStatic))

	// The file itself (relay.go).
	mux.HandleFunc("PUT /send/{id}", rl.handleSend)
	mux.HandleFunc("GET /d/{id}", page(rl.handleReceive))
	if rl.encrypt {
		mux.HandleFunc("GET /dl/{token}", page(handleDownloadWorker))
	}

	mux.HandleFunc("GET /hello/{name}", page(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hi %s\n", r.PathValue("name"))
	}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintln(w, "ok")
	})
	return mux
}
