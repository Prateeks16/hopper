# Hopper, step 1: a live transfer

This guide has two parts. Step 1 is the engine that moves the file. [Step 2](#step-2-the-web-page) is the web page on top of it.

One person uploads a file to the server under an ID, and another person downloads it with the same ID. Both are online at the same time, and the server passes the bytes straight from one to the other. It never writes the file to disk and never holds the whole file in memory, so a 10 GB file costs no more memory than a 10 KB one.

What it promises: if the sender's connection breaks, the receiver's download fails, and does not look like a complete file. If the receiver disconnects, the sender's upload is stopped with an error, even if the sender had paused. To keep the first promise, the server refuses HTTP/1.0, where a client cannot always tell a broken download from a finished one.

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
2. **`relay.go`**, from top to bottom: first the two types (`transfer` and `relay`), then `add`, `take`, `giveUp` and `finish`, which use the map. (`record` and `peek` belong to step 2.)
3. **`handleSend`**, and the two functions it calls: `waitForReceiver` and `sendBody`.
4. **`handleReceive`** and `receiveBody`. Keep `sendBody` next to them, because the two run at the same time. The bytes go through the pipe, and the result comes back through the `received` channel.
5. **`refuseUpload`**: why saying "no" to an upload takes more than one line.
6. **`relay_test.go`**: start with `TestFileArrivesUnchanged`, then `TestReceiverLeavesWhileSenderIsPaused`. Each test shows one promise the server makes.

Everything is in one package (`main`), because the program is small and this way there is only one folder to follow. If the relay grows, it can move to its own package later.

## Go ideas used here

| Idea | In one line | Where |
|---|---|---|
| Handler and route | A function that answers one kind of request | `routes` in `main.go` |
| Path value | The `{id}` part of the URL | `handleSend`, `handleReceive` |
| Goroutine | A function running at the same time as others | `go func()` in `main` and `sendBody`; net/http starts one per connection |
| Channel | A way for goroutines to send values or signals | `claimed` and `received` in `transfer` |
| `select` | Wait until one of several channels is ready; if several are, Go picks one at random | `waitForReceiver`, `main` |
| Mutex | A lock, so only one goroutine uses the map at a time | `relay`, `add`, `take`, `finish` |
| `defer` | Run this when the function returns | `add`, `take`, `finish`, `main` |
| Pipe | Connects a writer to a reader and stores nothing | created in `handleSend` |
| `io.Copy` | Streams from a reader to a writer (see below) | `sendBody`, `receiveBody` |
| Interface | Any type with the right methods fits, such as `io.Reader` | `body io.Reader` in `sendBody`; `endless` in the tests |
| Context | Tells running code that it is time to give up | `r.Context()` in `waitForReceiver`; `main` |
| `context.AfterFunc` | Call a function when a context is cancelled | `receiveBody` |
| Deadline | Makes a read fail after a set time, so it cannot wait forever | `sendBody`, `refuseUpload` |
| Ticker and timeout | A signal every few seconds, or once after a while | `waitForReceiver` |
| Named errors, `%w`, `errors.Is` | Label an error, then check for the label | top of `relay.go`, `sendBody`, `replyToSender` |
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

- **No resume.** If the connection drops, both people start again from zero.
- **Both must be online.** Nothing is stored, and a sender waits 10 minutes at most.
- **The first visit to `/d/{id}` uses it up.** Chat apps often open a link to make a preview, and that would take the file. Step 2 solves this: people share the `/r/{id}` page, which has a download button.
- **IDs can be guessed if you choose them yourself.** Whoever asks for `test1` first gets the file. The web page from step 2 makes a long random ID for each transfer, which nobody can guess. But the server still accepts a weak ID from curl, so use a random one there too once it is online.
- **A frozen connection can hang.** If one side stalls but stays connected, the other waits with it, because there is no limit on idle time yet.
- **"Sent" does not mean "saved".** The sender sees `sent ... bytes` once the server has written and flushed the last byte to the receiver's connection. The server cannot know if the receiver's computer got it or saved the file.
- **The heartbeat is not tested behind a proxy.** While a sender waits, the server sends a `102` reply every 5 seconds. Proxies such as nginx and Cloudflare treat these in their own ways: nginx may not accept them, and it collects the whole upload first by default, while Cloudflare expects a final reply about 2 minutes after a `102`. Test this again before putting the server behind one.
- **Only this computer can connect,** and there is no encryption (HTTPS) yet. Both come with deployment.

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
4. **`record`, `add`, `take`, `end` and `peek` in `relay.go`**. Think of cloakroom tickets. `add` writes a new ticket that says "waiting". `take` changes it to "sending". `end` writes down how it went, such as "delivered" or "failed". `peek` only reads the ticket.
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
