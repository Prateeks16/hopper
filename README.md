# Hopper

Send a large file to someone with a link. The file streams live from the sender, through a small Go server, to the receiver. The server never stores it.

> **Status:** The live relay, web pages, and server limits are ready for a small public pilot. See the [deployment guide](deploy/DEPLOY.md) for the HTTPS setup and checks to run on the VM.

## How it works

```
sender  --PUT /send/{id}-->  server (io.Pipe, nothing stored)  --GET /d/{id}-->  receiver
```

1. The send page makes a random ID and starts uploading the file under it. The upload waits until someone asks for that ID.
2. The receiver opens the link, `/r/{id}`, and presses Download. The bytes go straight from the sender's upload into the receiver's download.
3. Memory use stays flat whatever the file size: a 3 GB transfer used about 12 MB.

If either side drops out or stalls during the copy, the other gets an error. A broken download reports an error to the client.

## Try it

You need [Go](https://go.dev/dl/) 1.27 or newer.

```sh
go run .
```

Open <http://localhost:8080> in a browser:

1. Choose a file, or drop it on the page.
2. Copy the link and give it to the other person. On this computer, open it in a second window.
3. Keep the page open. The file starts moving when the other person presses Download.

Each link works once. Opening the link page leaves the file available, including when a chat app opens the page to make a preview.

The server listens on `localhost:8080`, so only your own computer can reach it. Use `-addr` to change that: `go run . -addr :8080` also lets in other devices on your network, such as your phone. Open the page at your computer's network address then, because the link is made from the address you opened.

`go build` makes a single program with the web pages inside it.

## Server flags

| Flag | Default | What it controls |
|---|---|---|
| `-addr` | `localhost:8080` | Address to listen on. |
| `-idle` | `2m` | How long the file copy waits for a read or write to make progress. The sender can still wait up to 10 minutes for a receiver to arrive. |
| `-max-transfers` | `20` | Total slots for waiting and running transfers. |
| `-max-transfers-per-ip` | `5` | Waiting and running transfer slots per public IPv4 address or IPv6 /64. |
| `-max-file-size` | `0` | Maximum file size in bytes. Zero allows files of any size. |
| `-trust-proxy` | `false` | Use the last `X-Forwarded-For` address from a loopback peer. Enable it with Caddy on the same machine and bind Hopper to `127.0.0.1`. |

Each public IPv4 address or IPv6 /64 gets 60 upload attempts per UTC hour, 120 page, static, and download requests per minute, and a separate allowance of 600 status requests per minute. A sending tab uses about 60 status requests per minute. People behind the same public IPv4 address or on the same IPv6 /64 share the quotas and transfer slots.

## From the command line

Send a file. The command waits until someone receives it:

```sh
curl -T movie.mp4 "http://localhost:8080/send/test1?name=movie.mp4"
```

Choose a new ID for each upload. An ID that was used in the last hour is refused with 409.

In another terminal, receive it:

```sh
curl -o received.mp4 http://localhost:8080/d/test1
```

On Windows PowerShell, type `curl.exe` instead of `curl`.

## API

| Request | What it does |
|---|---|
| `GET /` | The page for sending a file. |
| `GET /r/{id}` | The page for receiving it: file name, size and a Download button. It does not use up the transfer. 404 if no sender is waiting with this ID. |
| `GET /status/{id}` | How the transfer is doing, for example `{"state":"waiting"}`. See the list of states below. 404 with `{"state":"unknown"}` if the ID is not known. |
| `GET /static/{file}` | Styles, scripts and the icon. |
| `GET /healthz` | Returns `200` and `ok` without using a rate-limit allowance. |
| `PUT /send/{id}?name=<file name>` | Upload a file. `id` is 1 to 64 letters, digits, `-` or `_`. `name` is optional and is made safe before use. Waits up to 10 minutes for a receiver. Each ID works for one upload only. |
| `GET /d/{id}` | Download the file. Each upload can be downloaded once. |

Status codes for uploads, downloads, and pages:

| Status | Meaning |
|---|---|
| 200 | Done |
| 400 | Bad ID, or the upload broke off |
| 404 | No sender is waiting with this ID |
| 408 | No receiver came within 10 minutes, or the upload stalled during the copy |
| 409 | This ID is in use, or was used in the last hour. Choose a new one. |
| 413 | The upload exceeds the configured file size limit |
| 429 | This client has used its request allowance or filled its transfer slots. Quota responses include `Retry-After` in seconds. For slots, wait for a transfer from the same IP or prefix to finish. |
| 502 | The receiver left or the download stalled |
| 503 | The server is shutting down or all transfer slots are busy |
| 505 | HTTP/1.1 or newer is required |

States in `GET /status/{id}`. The final states can be read for one hour after the end, unless the server restarts:

| State | Meaning |
|---|---|
| `waiting` | No receiver yet |
| `sending` | A receiver is downloading |
| `delivered` | Final: every byte was passed on |
| `failed` | Final: the receiver left, the copy stalled, or a streaming upload exceeded the size limit |
| `cancelled` | Final: the sender left before the end |
| `expired` | Final: no receiver came within 10 minutes |
| `stopped` | Final: the server was shutting down |

## Tests

```sh
go vet ./...
go test ./...
```

The tests cover transfers, disconnects, stalls, upload and rate limits, proxy IP handling, and unsafe file names. They also check that opening the link page leaves the file available.

## Learning from the code

Hopper is also a project for learning Go. [LEARNING.md](LEARNING.md) explains what to read in which order and where each Go idea (goroutines, channels, `select`, mutexes, contexts, pipes) appears in the code.

## Roadmap

- [x] **Step 1:** live transfer through the server, on one computer
- [x] **Step 2:** a web page to send and receive, with no install
- [x] **Step 4:** public server limits and an HTTPS deployment guide
- [ ] **Next (step 3):** resume after a dropped connection

Later: direct device-to-device transfers, and links that still work when the sender is offline.

## License

[MIT](LICENSE)
