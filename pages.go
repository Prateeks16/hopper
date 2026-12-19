package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"path"
)

// The line starting with //go:embed is an instruction to the Go compiler: pack
// the whole web folder into the program. The finished hopper.exe then carries
// its own pages, so there is only one file to copy to a server. The instruction
// must sit directly above the variable, with no space after the slashes.
//
//go:embed web
var webFiles embed.FS

// A template is a page with gaps, such as {{.Name}}, that we fill in for each
// visitor. html/template also makes every value harmless first ("escaping"). The
// file name comes from a stranger, who could call a file <script>...</script>.
// Escaping turns < into &lt;, so the browser shows the name and never runs it.
//
// Must stops the program at startup if a template has a mistake in it. That is
// better than finding out when the first visitor arrives.
var templates = template.Must(template.ParseFS(webFiles, "web/receive.html", "web/gone.html"))

// contentSecurityPolicy tells the browser to load scripts, styles and images
// from our own server only, and never to run a script written inside the page.
// It is a second safety net: if someone did get a script into a page, the browser
// would refuse to run it. The rest stops other sites from showing Hopper inside
// a frame of theirs, and turns off two features we do not use.
const contentSecurityPolicy = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// setPageHeaders sets the headers that the replies in this file need.
func setPageHeaders(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Content-Type-Options", "nosniff") // trust our Content-Type, do not guess

	// Browsers normally tell the next site which page you came from. Our
	// addresses contain the secret ID, so they must not be passed on.
	header.Set("Referrer-Policy", "no-referrer")

	// Keep no copies. A saved /r page could offer a file that is long gone, and
	// saved scripts could be too old for the server they talk to.
	header.Set("Cache-Control", "no-store")
}

// handleSendPage serves GET /, the page for sending a file. It is the same for
// everybody, so it is a plain file and not a template.
func handleSendPage(w http.ResponseWriter, r *http.Request) {
	setPageHeaders(w)
	http.ServeFileFS(w, r, webFiles, "web/send.html")
}

// staticTypes lists the kinds of files in web/static. Go can work out the type
// from the extension, but on Windows it asks the registry, where other programs
// sometimes change the answer for .js. The browser would then refuse the script.
var staticTypes = map[string]string{
	".css": "text/css; charset=utf-8",
	".js":  "text/javascript; charset=utf-8",
	".svg": "image/svg+xml",
}

// handleStatic serves GET /static/{file}: the styles, scripts and icon.
func handleStatic(w http.ResponseWriter, r *http.Request) {
	setPageHeaders(w) // also for a 404, so that no browser remembers it

	file := r.PathValue("file")
	contentType, known := staticTypes[path.Ext(file)]
	content, err := webFiles.ReadFile("web/static/" + file)
	if !known || err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	if file == "sw.js" {
		// A service worker may only handle addresses below its own folder,
		// unless the server allows more. Allow exactly /dl/, the encrypted
		// download addresses, and nothing else on the site.
		w.Header().Set("Service-Worker-Allowed", "/dl/")
	}
	w.Write(content)
}

// handleDownloadWorker answers GET /dl/{token} when the browser's service worker
// did not take the request (see web/static/sw.js). The worker normally answers
// these addresses itself, inside the browser, so reaching the server means the
// download cannot start this way. The receive page notices and tries another.
func handleDownloadWorker(w http.ResponseWriter, r *http.Request) {
	setPageHeaders(w)
	http.Error(w, "Open the download from its Hopper link.", http.StatusNotFound)
}

// handleReceivePage serves GET /r/{id}, the link that the sender shares.
//
// It only looks at the transfer and does not claim it. Chat apps open every link
// they see to build a preview, so a link that started the download at once would
// give the file to the chat app. Here the file moves only when a person presses
// the Download button, which leads to /d/{id}.
func (rl *relay) handleReceivePage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, unknown := rl.availableDownload(id)
	if t == nil {
		// A sender can share a ZIP link before their first PUT reaches Hopper.
		// An unknown ID might still become available, so offer to check again.
		if !unknown {
			id = ""
		}
		renderPage(w, http.StatusNotFound, "gone.html", struct{ CheckID string }{id})
		return
	}

	// The template can use the fields of this struct: {{.Name}} and so on. Their
	// names start with a capital letter because html/template is another package,
	// and other packages can only see capitalised names.
	renderPage(w, http.StatusOK, "receive.html", struct {
		ID, Name, Size, Meta string
		Resumable            bool
	}{t.id, t.name, humanSize(t.size), t.meta, t.resumable})
}

func (rl *relay) availableDownload(id string) (t *transfer, unknown bool) {
	if !validID.MatchString(id) {
		return nil, false
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rec := rl.records[id]
	if rec != nil && (rec.state == stateWaiting || (rec.pause != nil && rec.pause.waitingFor == waitingForReceiver)) {
		return rec.transfer, false
	}
	return nil, rec == nil && rl.usedLinks.state(id) == ""
}

// renderPage fills in a template and sends the result.
func renderPage(w http.ResponseWriter, status int, name string, data any) {
	// Fill in the page in memory first. If that fails halfway, we can still send
	// a proper error, because nothing has gone out to the visitor yet.
	var page bytes.Buffer
	if err := templates.ExecuteTemplate(&page, name, data); err != nil {
		log.Printf("page %s: %v", name, err)
		http.Error(w, "could not show this page", http.StatusInternalServerError)
		return
	}

	setPageHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

// handleStatus serves GET /status/{id}. The send page asks it once a second how
// the transfer is doing, because the browser cannot tell: it reports the first
// few megabytes as sent while they are still waiting in a buffer. After the end
// the answer is the final state, for as long as we remember the ID.
func (rl *relay) handleStatus(w http.ResponseWriter, r *http.Request) {
	setPageHeaders(w)
	w.Header().Set("Content-Type", "application/json")

	status := rl.status(r.PathValue("id"))
	if status.State == "unknown" {
		w.WriteHeader(http.StatusNotFound)
	}
	json.NewEncoder(w).Encode(status)
}

type statusInfo struct {
	State      string `json:"state"`
	Bytes      *int64 `json:"bytes,omitempty"`
	WaitingFor string `json:"waitingFor,omitempty"`
	Offset     *int64 `json:"offset,omitempty"`
	Pause      int    `json:"pause,omitempty"`
	Attempt    int64  `json:"attempt,omitempty"`
}

func (rl *relay) status(id string) statusInfo {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rec := rl.records[id]
	if rec == nil {
		if state := rl.usedLinks.state(id); state != "" {
			return statusInfo{State: state}
		}
		return statusInfo{State: "unknown"}
	}
	status := statusInfo{State: rec.state}
	if rec.transfer != nil {
		bytes := rec.bytes // copy the number while holding the lock
		status.Bytes = &bytes
		status.Attempt = rec.attempt
		if rec.pause != nil && !rec.pause.between {
			status.WaitingFor = rec.pause.waitingFor
			status.Offset = &bytes
			status.Pause = rec.pauses
		}
	}
	return status
}

// humanSize writes a number of bytes the way people do, such as "1.5 GB". One KB
// is 1000 bytes, as on phones, Macs and disk labels. (Windows divides by 1024 and
// so shows slightly smaller numbers.) formatSize in send.js follows the same rules.
func humanSize(bytes int64) string {
	if bytes < 0 {
		return "unknown size"
	}
	if bytes < 1000 {
		return fmt.Sprintf("%d B", bytes)
	}
	size := float64(bytes) / 1000
	unit := "KB"
	for _, larger := range []string{"MB", "GB", "TB"} {
		if size < 999.95 { // 999.95 and up would be rounded to "1000.0"
			break
		}
		size /= 1000
		unit = larger
	}
	return fmt.Sprintf("%.1f %s", size, unit)
}
