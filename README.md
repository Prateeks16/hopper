# Hopper

Send a large file to someone with a link. The file streams live from the sender, through a small Go server, to the receiver. The server never stores it.

> **Status: early.** This is step 1: the transfer engine, tested on one computer. There is no web page yet, and it is not ready to run on the internet. See [Roadmap](#roadmap).

## How it works

```
sender  --PUT /send/{id}-->  server (io.Pipe, nothing stored)  --GET /d/{id}-->  receiver
```

1. The sender uploads a file under an ID. The upload waits until someone asks for that ID.
2. The receiver downloads it with the same ID. The bytes go straight from the sender's upload into the receiver's download.
3. Memory use stays flat whatever the file size: a 3 GB transfer used about 12 MB.

If either side drops out, the other gets an error. A broken download never looks like a complete file.

## Try it

You need [Go](https://go.dev/dl/) 1.27 or newer.

```sh
go run .
```

The server listens on `localhost:8080`. Use `-addr` to change that, for example `go run . -addr localhost:9000`.

In a second terminal, send a file. The command waits until someone receives it:

```sh
curl -T movie.mp4 "http://localhost:8080/send/test1?name=movie.mp4"
```

In a third terminal, receive it:

```sh
curl -o received.mp4 http://localhost:8080/d/test1
```

On Windows PowerShell, type `curl.exe` instead of `curl`.

## API

| Request | What it does |
|---|---|
| `PUT /send/{id}?name=<file name>` | Upload a file. `id` is 1 to 64 letters, digits, `-` or `_`. `name` is optional and is made safe before use. Waits up to 10 minutes for a receiver. |
| `GET /d/{id}` | Download the file. Each upload can be downloaded once. |

| Status | Meaning |
|---|---|
| 200 | Done |
| 400 | Bad ID, or the upload broke off |
| 404 | No sender is waiting with this ID |
| 408 | No receiver came within 10 minutes |
| 409 | A sender with this ID is already waiting |
| 502 | The receiver left before the end |
| 503 | The server is shutting down |
| 505 | HTTP/1.1 or newer is required |

## Tests

```sh
go vet ./...
go test ./...
```

The tests cover normal transfers and what happens when either side disconnects or pauses, uploads are refused, or file names are unsafe.

## Learning from the code

Hopper is also a project for learning Go. [LEARNING.md](LEARNING.md) explains what to read in which order and where each Go idea (goroutines, channels, `select`, mutexes, contexts, pipes) appears in the code.

## Roadmap

- [x] **Step 1:** live transfer through the server, on one computer
- [ ] **Step 2:** a web page to send and receive, with no install
- [ ] **Step 3:** resume after a dropped connection
- [ ] **Step 4:** run on the internet, with HTTPS, random unguessable links and idle time limits

Later: direct device-to-device transfers, and links that still work when the sender is offline.

## License

[MIT](LICENSE)
