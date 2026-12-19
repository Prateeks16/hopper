# Hopper, step 1: a live transfer

Step 1 is the engine that moves the file. [Step 2](#step-2-the-web-page) is the web page on top of it. [Resume](#step-3-resume) adds a way to reconnect, and [Step 4](#step-4-getting-ready-for-the-internet) adds server limits and a way to deploy it. [Step 5](#step-5-qr-codes-and-used-links) adds a QR code and keeps used links from reopening after a restart.

One person uploads a file to the server under an ID, and another person downloads it with the same ID. Both are online at the same time, and the server passes the bytes straight from one to the other. It never writes the file to disk and never holds the whole file in memory, so a 10 GB file costs no more memory than a 10 KB one.

A broken download must show up as incomplete. If the receiver disconnects, the sender's upload is stopped, even when its connection has gone quiet. Hopper refuses HTTP/1.0 because that version can make a broken download of unknown size look complete.

```
 sender                          server                          receiver
 ------        ------------------------------------------        --------

 PUT /send/abc --> handleSend                 handleReceive <-- GET /d/abc
                       |                            |
                       |   1. add     +---------+   |
                       +------------> | waiting | <-+  2. take
                                      |  (map)  |
                                      +---------+

                           3. the bytes flow:
 file ===========> sendBody =====> io.Pipe =====> receiveBody ===========> file
```

The map is only for finding each other. The bytes go through the pipe.

## What to read, in this order

1. **`main.go`**: how the server starts, which URL goes to which function, and how it stops.
2. **`relay.go`**, from top to bottom: first the types (`transfer`, `record`, and `relay`), then `add`, `giveUp`, and `end`, which use the map. The matching `take` function is in **`resume.go`**.
3. **`handleSend`** and `waitForReceiver` in **`relay.go`**, then `sendBody` in **`stream.go`**.
4. **`handleReceive`** in **`relay.go`**, then `receiveBody` in **`stream.go`**. Read both copy functions together. They run at the same time. The bytes go through the pipe, and the result comes back through the `received` channel.
5. **`refuseUpload`**: why saying "no" to an upload takes more than one line.
6. **`relay_test.go`**: start with `TestFileArrivesUnchanged`, then `TestReceiverLeavesWhileSenderIsPaused`. Each test shows one promise the server makes.

Everything is in one package (`main`), because the program is small and this way there is only one folder to follow. If the relay grows, it can move to its own package later.

## Go ideas used here

| Idea | In one line | Where |
|---|---|---|
| Handler and route | A function that answers one kind of request | `routes` in `main.go` |
| Path value | The `{id}` part of the URL | `handleSend`, `handleReceive` |
| Goroutine | A function running at the same time as others | `main.go` and `sendBody` in `stream.go` |
| Channel | A way for goroutines to send values or signals | `transfer.claimed` and `uploadAttempt.received` |
| `select` | Wait until one of several channels is ready; if several are, Go picks one at random | `waitForReceiver`, `main` |
| Mutex | A lock, so only one goroutine uses the map at a time | `relay`, `add`, `take`, `finishAttempt` |
| `defer` | Run this when the function returns | `add`, `take`, `finishAttempt`, `main` |
| Pipe | Connects a writer to a reader and stores nothing | created in `newUploadAttempt` |
| `io.Copy` | Streams from a reader to a writer (see below) | `sendBody`, `receiveBody` in `stream.go` |
| Interface | Any type with the right methods fits, such as `io.Reader` | `uploadReader` in `stream.go`; `endless` in the tests |
| Context | Tells running code that it is time to give up | `r.Context()` in `waitForReceiver`; `main` |
| `context.AfterFunc` | Call a function when a context is cancelled | `copyDownload` in `stream.go` |
| Deadline | Makes a read or write fail after a set time, so it cannot wait forever | `stream.go` and `refuseUpload` |
| Ticker and timeout | A signal every few seconds, or once after a while | `waitForReceiver` |
| Named errors | Give different failures names the code can check | top of `relay.go`, `replyToSender` |
| `panic` with `http.ErrAbortHandler` | Break the connection on purpose | `handleReceive` |
| Method | A function that belongs to a type: `func (rl *relay) ...` | most of `relay.go` |
| Table test | One test run over a list of cases | `TestFileNameIsMadeSafe` |

Two details worth knowing:

- **When handlers run at the same time.** Over HTTP/1, requests on one connection are handled one after another. Different connections are handled at the same time, and that is why the map needs a mutex.
- **Why memory stays small.** `io.Copy` normally uses a 32 KB buffer, but it can hand the work to the reader or writer if they have their own way to copy (`WriterTo` and `ReaderFrom`). So `io.Copy` alone does not promise low memory use. Here the pipe does: it stores nothing, and the sender's side waits until the receiver's side has taken each piece.

## Run it

```powershell
cd P:\Hopper
go run .
```

Stop it with Ctrl+C. Waiting senders are told right away, and running transfers get 10 seconds to finish. To use another port, run `go run . -addr localhost:9000`.

**If every request answers `404 page not found`,** an older copy of the server is probably still running in another terminal. Windows can let an old copy on `:8080` and a new one on `localhost:8080` run side by side, and the old one may get your requests. Stop it with Ctrl+C in its own terminal. Hopper's own 404 says `no sender is waiting with this ID`.

## Run the tests

```powershell
go vet ./...
go test ./...
go test -v -run TestReceiverLeavesMidway
```

`go vet` looks for common mistakes. The last command runs one test and shows its log.

## Try it by hand

Start the server, then open two more PowerShell terminals. Write `curl.exe`, not `curl`: in Windows PowerShell, `curl` is another command.

**Terminal 1, the sender.** Use any large file. The command waits until the receiver arrives.

```powershell
curl.exe -T "C:\path\to\movie.mp4" "http://localhost:8080/send/test1?name=movie.mp4"
```

**Terminal 2, the receiver.**

```powershell
curl.exe -o "$env:TEMP\received.mp4" "http://localhost:8080/d/test1"
```

**Compare the two files.** The hashes must be the same.

```powershell
Get-FileHash "C:\path\to\movie.mp4"
Get-FileHash "$env:TEMP\received.mp4"
```

Things to try:

- Press Ctrl+C in one terminal halfway through, and see what the other one says. Adding `--limit-rate 5M` to the sender's command gives you time to do it.
- Start the receiver first (404), or two senders with the same ID (409).
- Send a second file with an ID you have used already. The server refuses it (409), because an ID works for one upload only. So choose a new ID each time: `test2`, `test3` and so on. The server forgets used IDs after an hour, or when you restart it.
- Open `http://localhost:8080/d/test1` in a browser instead of using curl. The file gets the name from `?name=`.

## What breaks, and what later steps fix

- **Uploads without a resume key or length.** If the connection drops, both people start again from zero. The web flow supplies both for ordinary files.
- **Both must be online.** Nothing is stored, and a sender waits 10 minutes at most.
- **The first visit to `/d/{id}` uses it up.** Chat apps often open a link to make a preview, and that would take the file. Step 2 solves this: people share the `/r/{id}` page, which has a download button.
- **IDs can be guessed if you choose them yourself.** Whoever asks for `test1` first gets the file. The web page from step 2 makes a long random ID for each transfer, which nobody can guess. But the server still accepts a weak ID from curl, so use a random one there too once it is online.
- **"Sent" does not mean "saved".** The sender sees `sent ... bytes` once the server has written and flushed the last byte to the receiver's connection. The server cannot know if the receiver's computer got it or saved the file.
- **Wait for the heartbeat check when deploying.** While a sender waits, Hopper sends a `102` reply every 5 seconds. The [deployment guide](deploy/DEPLOY.md#check-after-deploy) shows how to check that Caddy forwards it.

# Step 2: the web page

Now people can use Hopper from a browser, on a laptop or a phone, without curl. The server has two pages: one to send a file and one to receive it. The relay from step 1 still does the real work, and learned two new things: to answer the question "how is this transfer doing?", and to refuse an ID that was used before. The pages are packed inside the program, so Hopper is still a single file to copy to a server.

```
 sender's browser                  server                  receiver's browser
 ----------------        --------------------------        ------------------

 1. open /          -->  the send page

 2. pick a file
    PUT /send/{id}  -->  waits for a receiver

 3. share the link  ~~~~~~~ by WhatsApp ~~~~~~~~~~~~~~~~>  4. open /r/{id}
                         only looks, takes nothing    <--     file name, size

                         takes the transfer           <--  5. press Download
 file =================> sendBody => pipe => receiveBody      GET /d/{id}
                                                      ===> file

 (meanwhile, once a second)
 GET /status/{id}   -->  {"state":"waiting"}, then {"state":"sending"},
                         and at the end {"state":"delivered"}
```

**Why is there an `/r` page at all?** WhatsApp and Slack open every link in a chat to build the little preview, so a link straight to `/d/{id}` would give the only copy of the file to WhatsApp. The `/r` page can be opened a hundred times without harm, because only the Download button takes the file.

## What to read, in this order

1. **`routes` in `main.go`**: four new lines, one for each new address.
2. **`pages.go`**, from top to bottom. It is short, and each function answers one kind of request.
3. **`web/receive.html`** next to `handleReceivePage`: see how `{{.Name}}` in the page gets its value from the Go code.
4. **`record`, `add`, and `end` in `relay.go`**, then `take` in `resume.go` and `status` in `pages.go`. Think of cloakroom tickets. `add` writes a new ticket that says "waiting". `take` changes it to "sending". `end` writes down how it went, such as "delivered" or "failed". `status` reads the ticket.
5. **`pages_test.go`**: start with `TestReceivePageDoesNotClaim`. It opens the link three times, like a chat app would, and then checks that the file is still there.
6. **`web/static/send.js`**, if you are curious. This is JavaScript and not Go: it picks the file, starts the upload and moves the progress bar.

## New Go ideas

To try an example, make a new empty folder, save the code there as `main.go`, and type `go run main.go`. The output shown is what it really prints.

### 1. `{$}`: the path ends here

Think of a receptionist. Told "take everyone for building A", they also let in people asking for a room that does not exist. `{$}` means "only people who asked for the front door itself".

```go
package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
)

func main() {
	for _, pattern := range []string{"GET /", "GET /{$}"} {
		mux := http.NewServeMux()
		mux.Handle(pattern, http.NotFoundHandler())
		for _, path := range []string{"/", "/oops"} {
			_, match := mux.Handler(httptest.NewRequest("GET", path, nil))
			fmt.Printf("%-9s %-6s match: %v\n", pattern, path, match != "")
		}
	}
}
```

```
GET /     /      match: true
GET /     /oops  match: true
GET /{$}  /      match: true
GET /{$}  /oops  match: false
```

**In Hopper:** `GET /{$}` in `routes`. The send page answers `/`, and a mistyped address gets a 404.

### 2. `go:embed`: pack files into the program

Think of packing lunch in your bag, so that you do not have to find a shop when you arrive. Go puts a copy of the file into the program while building it.

Before you run this one, save a text file named `note.txt` in the same folder, with `Hello from a file!` in it. Do not press Enter at the end of the line. If you do (some editors do it for you), the line break becomes part of the text, and you see an extra empty line in the output.

```go
package main

import (
	_ "embed"
	"fmt"
)

//go:embed note.txt
var note string

func main() {
	fmt.Println(note)
}
```

```
Hello from a file!
```

Now try `go build main.go`, delete `note.txt`, and run `.\main.exe`. It still prints the text, because the text is inside the program.

**In Hopper:** `webFiles` at the top of `pages.go` holds the whole `web` folder. This also means that after changing a page you have to stop the server and start it again.

### 3. `html/template`: fill in a page safely

Think of a form letter: "Dear ____". The template is the letter, and Go fills in the blank. It also checks what goes into the blank. If somebody's "name" is really a piece of code, Go changes the special characters, so that the browser shows it as text and does not run it. This is called escaping.

```go
package main

import (
	"html/template"
	"os"
)

func main() {
	page := template.Must(template.New("page").Parse("<b>{{.}}</b>\n"))
	page.Execute(os.Stdout, "movie.mp4")
	page.Execute(os.Stdout, "<script>steal()</script>")
}
```

```
<b>movie.mp4</b>
<b>&lt;script&gt;steal()&lt;/script&gt;</b>
```

A browser shows `&lt;` as `<`, so the second line looks like the original name and does nothing.

**In Hopper:** `handleReceivePage` fills in `web/receive.html`. The file name was chosen by a stranger, so this matters. `TestReceivePageEscapesFileName` checks it.

### 4. `encoding/json`: an answer that programs can read

A page is for people. When the JavaScript on the send page asks a question, it wants a short answer in a fixed shape, like a form with labelled boxes. JSON is that form. The text in backquotes says what to write on the label.

```go
package main

import (
	"encoding/json"
	"os"
)

type answer struct {
	State string `json:"state"`
}

func main() {
	json.NewEncoder(os.Stdout).Encode(answer{State: "waiting"})
}
```

```
{"state":"waiting"}
```

**In Hopper:** `handleStatus` in `pages.go`. It writes to `w`, the reply, where this example writes to the screen.

### 5. `time.AfterFunc`: set an alarm

Think of putting a cake in the oven. You set an alarm for later and go on with other things. When it rings, somebody does the job you named.

```go
package main

import (
	"fmt"
	"time"
)

func main() {
	tickets := map[string]string{"abc": "delivered"}
	done := make(chan bool)
	time.AfterFunc(time.Second, func() {
		delete(tickets, "abc")
		done <- true
	})
	fmt.Println("now:  ", len(tickets), "ticket")
	<-done // wait here until the alarm has rung
	fmt.Println("later:", len(tickets), "tickets")
}
```

```
now:   1 ticket
later: 0 tickets
```

**In Hopper:** `end` in `relay.go` sets an alarm for one hour, and then the server forgets the used ID. Without it, the list would get longer for as long as the server runs.

## Try it

Start the server with `go run .` and open `http://localhost:8080`. Pick a large file, copy the link, and open it in a second window.

- Reload the `/r` page a few times before you press Download. The file is still there.
- Press Download, then open the link again. Now it has been used.
- Look at `http://localhost:8080/status/` followed by the ID from your link, before and during the download.
- Cancel the download halfway, and see what the send page says.

**To try it with your phone** on the same Wi-Fi, start the server with `go run . -addr :8080`. Windows may ask whether to allow it through the firewall. Find your computer's address with `ipconfig` (the "IPv4 Address", for example 192.168.1.20), and open `http://192.168.1.20:8080` on both devices. Do not use `localhost` for this: on the phone, that word means the phone. Everyone on that Wi-Fi can reach the server while it runs this way.

## Good to know

- **Each ID works once, and the server makes sure of that.** Chrome sometimes repeats a broken upload on its own, without telling the page. Without a rule against it, this would happen:

  ```
  1. Asha sends a film. Ravi starts the download and cancels it.
  2. Chrome quietly sends the film again, with the same ID.
  3. The used link works again, and whoever opens it can take the film.
  ```

  Now the server still has the ticket for that ID, marked "failed". It refuses the second upload with 409, and the link stays dead. `TestUsedIDIsRefused` checks this.
- **The page does not guess.** It shows what the server says under `/status/{id}`. If the question gets no answer, the page says that it is reconnecting, and leaves the upload alone.
- **The log does not show IDs.** The ID is the key to the file, and a log can be read by others. The log shows a short tag made from the ID instead (see `logTag`).
- **Phones are strict.** If the sender's phone locks, or the browser is in the background for a while, the phone may stop the upload, and both people have to start again. Hopper asks the phone to keep the screen on, but the phone only allows that over HTTPS, which comes with step 4. The Share button needs HTTPS too.
- **100% comes last.** The page stops at 99% until the server confirms that everything was passed on.

# Step 4: getting ready for the internet

Hopper now ends a transfer when the sender stops sending or the receiver stops reading for too long. It puts a cap on transfer slots and gives each client separate allowances for uploads, pages, and status checks. You can also set a maximum file size and use `/healthz` to check if the server is up. The [deploy guide](deploy/DEPLOY.md) shows how to put Caddy in front for HTTPS and use systemd to keep Hopper running.

## What to read, in this order

1. **`main.go`** for the flags, server settings, and shutdown signal.
2. **`stream.go`** with **`relay.go`** open next to it. The pipe is the same pipe from step 1. The upload and download now have deadlines at the socket ends.
3. **`limit.go`** for the three request counters and the check that decides whose IP is counted.
4. **`stream_test.go`** and **`limit_test.go`** for examples of a stalled side and a quota that resets.

## New Go ideas

Use a fresh `main.go` for each example, as in step 2.

### 1. A deadline for the next network operation

Think of calling someone and deciding how long you will wait for an answer each time you ask a question. Every question gets its own chance. Here the deadline has already passed, so flushing the response to the connection fails right away.

```go
package main
import (
	"net/http"
	"net/http/httptest"
	"time"
)
func main() {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := http.NewResponseController(w)
		c.SetWriteDeadline(time.Now().Add(-time.Second))
		println("flush failed:", c.Flush() != nil)
	}))
	defer s.Close()
	http.Get(s.URL)
}
```

```text
flush failed: true
```

**In Hopper:** `uploadReader.Read` and `downloadWriter.Write` in `stream.go` set a fresh deadline before each operation. The download also flushes under the deadline because a buffered write might never reach the socket. Each side clears its deadline when the operation finishes. If either side stalls, the pipe carries the failure to the other side.

### 2. A fixed window for counting requests

Imagine getting a fresh set of tickets every minute. Once you have used all your tickets, wait for the next minute. The example gives one ticket each minute and uses made-up times so there is no waiting.

```go
package main
import "time"

func main() {
	used := map[string]int{}
	var minute time.Time
	for _, second := range []int64{0, 1, 60} {
		start := time.Unix(second, 0).Truncate(time.Minute)
		if start != minute {
			used, minute = map[string]int{}, start
		}
		used["192.0.2.1"]++
		println("allowed:", used["192.0.2.1"] <= 1)
	}
}
```

```text
allowed: true
allowed: false
allowed: true
```

**In Hopper:** `retryAfter` in `limit.go` holds a mutex while it checks or updates the counter. It throws away the old map on the first request of the new window. Each client gets 60 upload attempts per hour, 120 page and download requests per minute, and 600 status checks per minute. Separate counters let people open a download page while other tabs check their uploads. A quota refusal includes how many more seconds to wait.

Think of the transfer cap like seats in a shared room. There are 20 seats, and `-max-transfers-per-ip` gives each client up to 5 by default. In `relay.go`, `add` checks both limits while it holds the lock and `end` gives the seat back. People behind the same public IPv4 address share those seats and request allowances. For IPv6, Hopper counts the first 64 bits as one client, because a device can choose many addresses with the same prefix. If a request counter map fills up, Hopper keeps counting the clients it already knows and admits newcomers without adding entries. The transfer slot limits still apply.

### 3. Read at most N bytes from a request

Imagine a conveyor belt that only accepts four items for an order. When the fifth arrives, the belt stops and tells you the order was too large.

```go
package main

import (
	"io"
	"net/http"
	"strings"
)

func main() {
	body := io.NopCloser(strings.NewReader("hello"))
	limited := http.MaxBytesReader(nil, body, 4)
	text, err := io.ReadAll(limited)
	println(string(text))
	println(err.Error())
}
```

```text
hell
http: request body too large
```

**In Hopper:** `handleSend` can refuse a declared size straight away. For a file without a declared size, `sendBody` wraps the request in `MaxBytesReader` and passes the bytes to the pipe as they arrive. The size error cuts the download short and gives the uploader a `413`.

### 4. Shut down when the operating system asks

The operating system sends a signal to ask a program to stop. Go can turn that signal into the same kind of context cancellation the relay already uses.

```go
package main
import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	println("waiting for a stop signal")
	<-ctx.Done()
	println("time to shut down")
}
```

On Windows, build with `go build -o signal-demo.exe main.go`, run `.\signal-demo.exe`, and press Ctrl+C or Ctrl+Break. On Linux you can also send `kill -TERM <pid>` from a second terminal.

```text
waiting for a stop signal
time to shut down
```

**In Hopper:** `main` listens for Ctrl+C and for SIGTERM from systemd. It tells still-waiting senders that the server is stopping, closes the listener, and gives running transfers up to 10 seconds to finish.

# Step 3: Resume

The server gives each upload attempt its own pipe and keeps track of how far the download got. If the sender drops, the open download waits for another upload starting at the next byte. If the receiver drops, the browser can ask for the bytes missing from its partial file, and the sender starts there. Hopper keeps the offsets, the secret key's hash, and a time limit in memory while paused.

```text
waiting for first download -> sending -> delivered
                                 |
        sender drops or          |              receiver drops or
        a newer PUT arrives      |              matching If-Range arrives
        +------------------------+----------------------------+
        v                                                     v
paused for sender                                    paused for receiver
same download stays open                             old PUT ends (424)
        |                                                     |
        |                                            GET Range: bytes=M-
        |                                                     v
        |                                            paused for sender at M
        |                                                     |
        +--- matching PUT from next byte     PUT from M ------+
                              |                  |
                              v                  v
                   sending on same download   sending on new 206

Too many drops or too long paused -> failed
```

Read `finishAttempt` and `take` in **`resume.go`**, then follow the pipe changes in `receiveBody` in **`stream.go`**. Think of a book that is being read aloud. If the reader's call drops, the listener stays on the line and the reader starts with the next word. If the listener's call drops, they call back and say which word they need to hear next.

Sometimes the other end still hears silence on the old call and has no way to tell that it dropped. The send tab numbers its PUTs, so Hopper can close an earlier pipe when it sees a higher number with the right key. It waits for the open download to account for the last bytes before it checks the new offset. On the receiver side, a matching `If-Range` tells Hopper that the requester has the current file's download headers and can replace the old connection.

Some browsers ask for a byte range on the first download. Hopper sends the whole file with `200`. If a later `If-Range` names a different file, Hopper also treats it as a request for the whole file. That request can restart the download while the transfer is waiting for a receiver.

## New Go ideas

Save each example as its own `main.go` and run `go run main.go`.

### 1. Send the rest of a file with Range and 206

Here the browser has the first two bytes of `hello`. It asks for everything from byte two onward, so the answer contains `llo`. The ETag labels the file version so the browser can check that the answer belongs with the bytes it already has.

```go
package main

import "net/http/httptest"

func main() {
	r := httptest.NewRequest("GET", "/file", nil)
	r.Header.Set("Range", "bytes=2-")
	r.Header.Set("If-Range", `"book"`)
	w := httptest.NewRecorder()
	w.Header().Set("ETag", `"book"`)
	w.Header().Set("Content-Range", "bytes 2-4/5")
	w.WriteHeader(206)
	w.Write([]byte("llo"))
	println(r.Header.Get("Range"), r.Header.Get("If-Range"), w.Code, w.Header().Get("Content-Range"), w.Body.String())
}
```

```text
bytes=2- "book" 206 bytes 2-4/5 llo
```

**In Hopper:** `downloadOffset` checks the range and the ETag. `handleReceive` sets the response headers. Hopper's position can be ahead of what the browser kept, so the upload may have to repeat some bytes.

### 2. Compare secret keys in constant time

A normal comparison can stop at the first wrong byte. A person guessing a secret might learn from the time that takes. Here both hashes get a full comparison. The answer is one for a match and zero for a mismatch.

```go
package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
)

func main() {
	stored := sha256.Sum256([]byte("example"))
	for _, attempt := range []string{"example", "another"} {
		guess := sha256.Sum256([]byte(attempt))
		fmt.Println(subtle.ConstantTimeCompare(stored[:], guess[:]))
	}
}
```

```text
1
0
```

**In Hopper:** `hashResumeKey` saves a fingerprint of the secret, and `resumeUpload` compares that fingerprint to the one from the new request. The separate ID in the link gives someone access to the download.

### 3. Publish an answer by closing a channel

One goroutine can write the answer and then close a channel. Another waits for the close before reading the answer. The close tells Go that the write happened first.

```go
package main

import "fmt"

func main() {
	ready := make(chan struct{})
	var next string
	go func() {
		next = "new pipe"
		close(ready)
	}()
	<-ready
	fmt.Println(next)
}
```

```text
new pipe
```

**In Hopper:** a matching PUT puts the new pipe in `transferPause.next` and closes `ready`. A timeout also closes `ready`, with an error for the download to read.

### 4. Cancel an alarm when the missing side returns

The pause timer is an alarm that calls a function. `Stop` returns true if it cancelled the alarm before the function started.

```go
package main

import (
	"fmt"
	"time"
)

func main() {
	alarm := time.AfterFunc(time.Hour, func() { fmt.Println("time ran out") })
	fmt.Println("alarm cancelled:", alarm.Stop())
}
```

```text
alarm cancelled: true
```

**In Hopper:** `releasePause` stops the timer when the transfer moves on. The alarm takes the map lock and checks that it still belongs to the current pause in case it started just as the new upload arrived.

# Step 5: QR codes and used links

The send page turns the link you can copy into a QR code right in your browser. With `-state-file`, Hopper saves a short note for each used link so it can refuse a repeat upload after restarting. The note contains a hash of the ID, the final state, and the expiry time.

## New Go ideas

Save each example as its own `main.go` and run `go run main.go`. The last two examples leave a small text file in the current folder.

### 1. Use a hash as a lookup key

A SHA-256 hash is a 32-byte fingerprint. Hopper can test whether an incoming ID matches a saved fingerprint without writing the ID to disk.

```go
package main

import (
	"crypto/sha256"
	"fmt"
)

func main() {
	id := []byte("hello")
	hash := sha256.Sum256(id)
	outcomes := map[[32]byte]string{hash: "delivered"}
	fmt.Printf("%x\n%s\n", hash, outcomes[sha256.Sum256(id)])
}
```

```text
2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824
delivered
```

**In Hopper**, `linkHash` gives the state file a lookup key. `add` and `status` use that key to find a saved outcome.

### 2. Append a line to a file

`O_APPEND` puts each write at the end. Hopper can add a new outcome without copying all the previous lines.

```go
package main

import "os"

func main() {
	os.WriteFile("notes.txt", []byte("first\n"), 0600)
	f, err := os.OpenFile("notes.txt", os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		panic(err)
	}
	f.WriteString("second\n")
	f.Close()
	data, _ := os.ReadFile("notes.txt")
	os.Stdout.Write(data)
}
```

```text
first
second
```

**In Hopper**, `usedLinkFile.append` opens the state file, writes one line and closes the file before the transfer handler returns.

### 3. Replace a file after the new copy is ready

Write the replacement beside the old file, close it, and rename it over the old one. If the write is interrupted, the old file is still there.

```go
package main

import "os"

func main() {
	os.WriteFile("outcomes.txt", []byte("old\n"), 0600)
	os.WriteFile("next.txt", []byte("still live\n"), 0600)
	if err := os.Rename("next.txt", "outcomes.txt"); err != nil {
		panic(err)
	}
	data, _ := os.ReadFile("outcomes.txt")
	os.Stdout.Write(data)
}
```

```text
still live
```

**In Hopper**, `usedLinkFile.rewrite` copies the unexpired outcomes to a temporary file. It replaces the state file only after the copy is written and closed.

# Step 6: Send several files or a folder

The send page packs the files into one ZIP in the browser. The archive stores the original bytes without compression and keeps the paths of files inside a folder. The receiver downloads one ZIP.

```text
[local header][file bytes] ... [central directory][ZIP64 end and locator, if needed][end record]
```

- A CRC-32 is a checksum ZIP readers use to catch damaged file bytes.
- The browser reads one slice at a time to compute each checksum before it writes the file's header.
- A Blob joins the headers and the original file references into one byte source.
- Slicing the Blob gives the uploader the remaining bytes after a disconnect.
- The central directory lists the names and byte positions of the files.
- ZIP readers interpret DOS timestamps as local time, so the browser writes them in the sender's time zone.
- ZIP64 uses wider numbers when a size, byte position, or entry count reaches the limit of a regular ZIP field.

Read `makeZip` in **`web/static/zip.js`**, then `prepareUpload` and `upload` in **`web/static/send.js`**. The Go relay handles a ZIP like any other download, so its byte count and size limit already include the entire archive. On an unknown link, **`web/static/gone.js`** checks for the transfer and reloads the current address when it finds one.

# Step 7: End-to-end encryption

Files sent from the web page are now encrypted in the sender's browser and decrypted in the receiver's browser. The key travels in the link after `#`, and browsers never send that part to any server, so Hopper relays bytes it cannot read. Plain `curl` uploads still work as before, without encryption.

```text
            the link: https://host/r/{id}#{key}
                                  |        |
sender's browser ----------- server ----------- receiver's browser
 has the key,          sees {id}, sizes,          has the key,
 encrypts              encrypted bytes            decrypts and checks
                       (no key, no file name)     every record
```

The file is cut into records of 64 KiB. Each record is sealed with AES-GCM, which adds a 16-byte tag:

```text
plain:  [record 0: 64 KiB] [record 1: 64 KiB] ... [last record: 0 to 64 KiB]
sent:   [record 0 | tag]   [record 1 | tag]   ... [last record | tag]
nonce:  [8 bytes: record number] [4 bytes: 1 for the last record, else 0]
```

- The tag proves a record was not changed. A record that fails its check is never passed on.
- The record number in the nonce stops records being swapped. The "last" flag stops a cut-off file from looking complete.
- A nonce must never repeat under one key with different contents. Each link gets a new random key, and record N always gets nonce N.
- Because record N always comes out the same, the sender can rebuild any byte range again after a disconnect. That is how resume still works.
- The file name and size are encrypted too, in the `Hopper-Meta` header. The receive page decrypts them with the key from the link.

Sending: the browser cannot stream an upload in every browser, so `send.js` sends the encrypted file in parts of about 16 MiB, each a `PUT` with a `Content-Range` header. The server joins the parts into the one download. Receiving: a service worker (`web/static/sw.js`) decrypts the stream as it arrives and hands it to the browser as a normal download, so a file of many GB never sits in memory. Where there is no service worker, the page decrypts up to 1 GB in memory instead.

Read `handlePart` in **`parts.go`**, `waitBetweenParts` in **`resume.go`**, then **`web/static/crypt.js`**, `sendPart` in **`web/static/send.js`**, **`web/static/sw.js`**, `decryptedStream` in **`web/static/download.js`**, and `openEncryptedLink` in **`web/static/receive.js`**.

## New Go ideas

The browser does the encryption with Web Crypto, but Go has the same tools. Save each example as its own `main.go` and run `go run main.go`.

### 1. Seal and open a record with AES-GCM

`Seal` encrypts and adds a tag. `Open` checks the tag first and returns an error if even one bit changed.

```go
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
)

func main() {
	key := make([]byte, 32) // all zeros: fine for an example, never for real
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)

	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce, 0)     // record number 0
	binary.BigEndian.PutUint32(nonce[8:], 1) // 1: this is the last record

	sealed := gcm.Seal(nil, nonce, []byte("hello"), nil)
	fmt.Println(len(sealed), "bytes: 5 of text and a 16-byte tag")

	opened, err := gcm.Open(nil, nonce, sealed, nil)
	fmt.Printf("%s %v\n", opened, err)

	sealed[0] ^= 1 // change one bit on the way
	_, err = gcm.Open(nil, nonce, sealed, nil)
	fmt.Println(err)
}
```

```text
21 bytes: 5 of text and a 16-byte tag
hello <nil>
cipher: message authentication failed
```

**In Hopper**, `crypt_test.go` uses exactly this to open what the browser code encrypted, record by record, and checks the last flag. The server itself never decrypts anything.

### 2. Split a header with `strings.Cut`

`strings.Cut` splits a string at the first separator and tells you if it was there. Three cuts read a `Content-Range` header.

```go
package main

import (
	"fmt"
	"strings"
)

func main() {
	header := "bytes 0-15/16"
	rest, ok := strings.CutPrefix(header, "bytes ")
	bounds, total, _ := strings.Cut(rest, "/")
	start, end, _ := strings.Cut(bounds, "-")
	fmt.Println(ok, start, end, total)
}
```

```text
true 0 15 16
```

**In Hopper**, `partSpan` in `parts.go` reads each part's position this way, then checks it: the part must start exactly where the download has got to, and its length must match `Content-Length`.
