# Hopper, step 1: a live transfer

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
2. **`relay.go`**, from top to bottom: first the two types (`transfer` and `relay`), then `add`, `take` and `remove`, which use the map.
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
| Mutex | A lock, so only one goroutine uses the map at a time | `relay`, `add`, `take`, `remove` |
| `defer` | Run this when the function returns | `add`, `take`, `remove`, `main` |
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
- Start the receiver first (404), or two senders with the same ID (409). If you stop a waiting sender, its ID is free again after about 10 seconds.
- Open `http://localhost:8080/d/test1` in a browser instead of using curl. The file gets the name from `?name=`.

## What breaks, and what later steps fix

- **No resume.** If the connection drops, both people start again from zero.
- **Both must be online.** Nothing is stored, and a sender waits 10 minutes at most.
- **No web page.** The sender needs curl.
- **The first visit uses up the link.** Chat apps often open a link to make a preview, and that would take the file. A web page with a download button solves this.
- **IDs can be guessed.** The sender picks the ID, so it can be a weak one like `test1`, and whoever asks for it first gets the file. An ID can also be used again, so an old link can lead to a new file. That is fine while only your computer can connect. **Before the server goes online, it must create long random link tokens that nobody can guess.**
- **A frozen connection can hang.** If one side stalls but stays connected, the other waits with it, because there is no limit on idle time yet.
- **"Sent" does not mean "saved".** The sender sees `sent ... bytes` once the server has written and flushed the last byte to the receiver's connection. The server cannot know if the receiver's computer got it or saved the file.
- **The heartbeat is not tested behind a proxy.** While a sender waits, the server sends a `102` reply every 5 seconds. Proxies such as nginx and Cloudflare treat these in their own ways: nginx may not accept them, and it collects the whole upload first by default, while Cloudflare expects a final reply about 2 minutes after a `102`. Test this again before putting the server behind one.
- **Only this computer can connect,** and there is no encryption (HTTPS) yet. Both come with deployment.
