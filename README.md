# Hopper

Send a large file, several files, or a folder to someone with a link. The download streams live from the sender, through a small Go server, to the receiver. Hopper never stores file contents or names on disk.

Hopper runs in two modes:

- **Home network** (`hopper`, the default): phones and laptops on the same Wi-Fi send files to each other through Hopper on one computer. Nothing to buy or set up.
- **Internet** (`hopper -internet`): a public server behind HTTPS. Files sent from the web page are encrypted end to end: the sender's browser encrypts them, the receiver's browser decrypts them, and the key is in the part of the link after `#`, which never reaches the server. Each client gets limits, and with `-state-file` used links stay used across restarts (Hopper records only SHA-256 hashes of used link IDs, their final states, and when the one-hour record expires).

> **Status:** both modes work, with resume. The internet mode is not deployed yet; see the [deployment guide](deploy/DEPLOY.md) for the HTTPS setup and checks to run on the VM.

## How it works

```
sender  --PUT /send/{id}-->  server (io.Pipe, live stream)  --GET /d/{id}-->  receiver
```

1. The send page makes a random ID. For several files or a folder, it prepares one ZIP in the browser. The upload waits until someone asks for that ID.
2. The receiver opens the link, `/r/{id}`, and presses Download. The bytes go straight from the sender's upload into the receiver's download.
3. On a home network the file goes up as it is, in one request. With `-internet`, the send page encrypts the file in the browser and uploads it in parts of about 16 MiB. The receive page decrypts it as it arrives; in Chrome, Edge and Firefox a service worker writes it straight to the downloads folder. The server only sees encrypted bytes and their size.
4. The pipe passes one piece at a time. In a local 1 GiB resume check, Hopper peaked at about 53 MiB of working set.

If the sender's connection drops during the copy, the download waits while the send tab reconnects and continues from the last byte Hopper sent. If the receiver's connection drops, their page reconnects by itself and continues from the last piece it checked, while both tabs stay open. For transfers that are not encrypted (home network, or `curl`), press **Resume** in the browser's downloads list instead. The browser can keep fewer bytes than Hopper sent, so Hopper asks the sender to resend from where the browser stopped. A reconnect with the right credentials can replace an old connection that still looks open to Hopper.

## Try it

You need [Go](https://go.dev/dl/) 1.27 or newer.

```sh
go run .
```

Hopper prints the address to open, such as `http://192.168.1.9:8080`. On Windows, allow Hopper through the firewall on private networks when asked, or phones cannot connect.

1. Open that address (or <http://localhost:8080>) on the computer, or the address on any phone on the same Wi-Fi.
2. Use **Choose files** or **Choose a folder**, or drop files or folders on the page.
3. Copy the link and give it to the other person, or scan the QR code below it with your phone's camera. On a small screen, press **Show QR code** first. The link uses the computer's Wi-Fi address, even when the page was opened as `localhost`.
4. Keep the page open. The file starts moving when the other person presses Download.

On a home network files are not encrypted, because browsers allow Web Crypto only on `https` pages and on `localhost`. Use a Wi-Fi you trust.

One file selected on its own is sent as-is. Several files or a folder become one uncompressed ZIP that keeps the folder structure, with up to 10,000 files. Empty folders are skipped. The browser reads the files during preparation and again as it uploads. Share the link as soon as it appears. If the recipient opens it during preparation, the page checks for the download for up to 10 minutes. They can also press **Check again**. On phones without a folder picker, choose the files individually.

**Who can receive big encrypted files (internet mode):** Chrome, Edge and Firefox on a computer or Android save the download as it arrives, whatever its size. Browsers without service workers (some private windows, some in-app browsers) decrypt in memory, up to 1 GB. iPhone Safari has not been tested yet; until it is, use a computer for files over 1 GB. The receiver must keep the tab open until the download finishes.

Each link is for one transfer. Opening the link page leaves the file available, including when a chat app opens the page to make a preview. If a download is interrupted and the browser has no Resume button, reopen the link and press **Download** to start that download from byte zero.

By default, a paused transfer has 10 minutes to resume. The send tab must stay open with access to the same file. A server restart, 20 pauses followed by another interruption, or an expired pause ends the transfer.

On a home network Hopper listens on every network interface (`:8080`). To keep it to your own computer, run `go run . -addr localhost:8080`. With `-internet` it listens on `localhost:8080` by default, for the HTTPS proxy in front of it.

`go build` makes a single program with the web pages inside it.

## Server flags

| Flag | Default | What it controls |
|---|---|---|
| `-internet` | `false` | Run as a public server: encrypt in the browser, limit each client, and listen on `localhost:8080` behind a proxy. |
| `-addr` | `:8080`, or `localhost:8080` with `-internet` | Address to listen on. |
| `-idle` | `2m` | How long the file copy waits for a read or write to make progress. The sender can still wait up to 10 minutes for a receiver to arrive. |
| `-resume-wait` | `10m` | How long a paused transfer can wait to resume. |
| `-max-transfers` | `20` | Total slots for waiting, running, and paused transfers. |
| `-max-transfers-per-ip` | `5` | With `-internet`: waiting, running, and paused transfer slots per public IPv4 address or IPv6 /64. |
| `-max-file-size` | `0` | Maximum download size in bytes, including ZIP headers. Zero allows any size. |
| `-trust-proxy` | `false` | With `-internet`: use the last `X-Forwarded-For` address from a loopback peer. Enable it with Caddy on the same machine and bind Hopper to `127.0.0.1`. |
| `-state-file` | empty | With `-internet`: file for keeping used links across restarts. Use a writable path in an existing directory. Hopper drops expired entries on startup and when it compacts the file. |

With `-internet`, each public IPv4 address or IPv6 /64 gets 60 upload attempts per UTC hour, 120 page, static, and download requests per minute, and a separate allowance of 600 status requests per minute. A sending tab uses about 60 status requests per minute. People behind the same public IPv4 address or on the same IPv6 /64 share the quotas and transfer slots.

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

A command-line sender can opt in to resume by including `Hopper-Resume-Key` and a known length on the first upload. On a reconnect, send the same key and use `offset` from the status to upload just the rest of the original file. To replace an upload that still looks active, send a higher `Hopper-Upload-Attempt` number as described below. A command-line receiver that kept a partial file can use `curl -C - -o received.mp4 ...` to request the remaining bytes after the old download ends.

## API

| Request | What it does |
|---|---|
| `GET /` | The page for sending a file. |
| `GET /r/{id}` | File name, size, and a Download button. Available while the transfer waits for its receiver. Opening the page leaves the download available. |
| `GET /status/{id}` | How the transfer is doing, for example `{"state":"sending","bytes":524288}`. 404 with `{"state":"unknown"}` for an unknown ID. |
| `GET /static/{file}` | Styles, scripts and the icon. `sw.js` is served with `Service-Worker-Allowed: /dl/`, so the service worker can only handle `/dl/` addresses. |
| `GET /dl/{token}` | Internet mode only. Answered inside the browser by the service worker, which streams the decrypted file. If the request reaches the server instead, it gets `404`. |
| `GET /healthz` | Returns `200` and `ok`, without using a rate-limit allowance in internet mode. |
| `PUT /send/{id}?name=<file name>` | Start a transfer and wait up to 10 minutes for a receiver. `id` is 1 to 64 letters, digits, `-` or `_`. The server makes the optional `name` safe for the receiver. |
| `PUT /send/{id}?offset=N` | Resume a paused upload or replace one whose connection still appears active. Supply the original resume key and exactly `size - N` bytes in `Content-Length`, starting at byte `N` of the original file. The original name still applies. |
| `GET /d/{id}` | The first accepted GET sends the whole file with `200`, even with a `Range` header. A returning receiver can send `Range: bytes=M-` for the remainder. A plain GET while waiting for the receiver starts from byte zero. |

**Encrypted uploads (the web page with `-internet`):** the file is sent as parts. Each part is a `PUT /send/{id}` with `Content-Range: bytes start-end/total` (end inclusive), a matching `Content-Length`, the resume key and an attempt number. The first part creates the transfer and must start at byte 0; every later part must start exactly where the download has got to. When a part ends before the end of the file, the download stays open and waits up to `-idle` for the next part, then pauses as for a dropped connection. The `Hopper-Meta` header (at most 1 KB, base64url) carries the encrypted file name, size and type; Hopper stores it with the transfer, puts it only into the receive page, and names the download `hopper-encrypted.bin`. Fetching an encrypted transfer with `curl` gives that encrypted file, which only the receive page can open. Uploads without `Content-Range` are plain transfers, as below.

To enable resume, the initial PUT supplies a positive `Content-Length` and a `Hopper-Resume-Key` header containing 16 random bytes encoded as unpadded base64url. Keep the key private and reuse it for every resumed PUT. Hopper keeps a hash of the key. Keyless and chunked uploads use the live relay with final errors on interruption.

Numbered senders start with `Hopper-Upload-Attempt: 1` and increase it on each new PUT. A higher number lets an authenticated sender stop an active upload and try to continue from the byte position in `status.bytes`. If additional bytes went through, the PUT gets `409`. Read the paused status for the exact `offset` and retry. An unnumbered PUT can resume when Hopper is already waiting for the sender.

For a resumable transfer, the download sends `Accept-Ranges: bytes` and a strong `ETag` that stays the same across attempts. A returning receiver may request one open-ended range with a start byte within the file and no farther than Hopper has sent. Include the matching ETag in `If-Range` to replace a download connection that still appears active. If the validator differs, Hopper treats the request as a plain GET. On a valid range, Hopper waits for the sender to resume and replies with `206`, `Content-Range: bytes M-(size-1)/size`, and `Content-Length: size - M`.

Status codes for uploads, downloads, and pages:

| Status | Meaning |
|---|---|
| 200 | Done |
| 206 | Resumed download with the requested part of the file |
| 400 | Bad ID, malformed initial resume key or attempt number, or the upload broke off |
| 404 | No download is available with this ID |
| 408 | The initial receiver wait ended, the upload stalled, or a returning receiver ran out of time waiting for a new PUT |
| 409 | ID already in use or used in the last hour, or resume rejected because of the key, offset, length, attempt number, or transfer state |
| 413 | The upload exceeds the configured file size limit |
| 416 | Unavailable or malformed range, including an active download with no `If-Range` validator |
| 424 | The receiver disconnected or stalled. The transfer is paused and the sender should check status. |
| 429 | Internet mode: this client has used its request allowance or filled its transfer slots. Quota responses include `Retry-After` in seconds. For slots, wait for a transfer from the same IP or prefix to finish. |
| 502 | The receiver left or stalled on an upload without resume, or the transfer reached the pause limit |
| 503 | The server is shutting down or all transfer slots are busy |
| 505 | HTTP/1.1 or newer is required |

Active status includes `bytes`, Hopper's position in the current download response. It can move backwards when the receiver comes back with an earlier offset. For a numbered sender, `attempt` is the highest upload attempt number Hopper accepted. A pause includes which side Hopper is waiting for, the current offset, and the pause number, for example:

```json
{"state":"paused","bytes":524288,"waitingFor":"sender","offset":524288,"pause":1,"attempt":1}
```

While `waitingFor` is `receiver`, the offset is informational. The returning receiver chooses the resume point and the status changes to `waitingFor: "sender"`. This uses the time remaining in the receiver's pause.

The final states can be read for one hour after the end. With `-state-file`, used links stay used for the remainder of that hour across restarts.

| State | Meaning |
|---|---|
| `waiting` | No receiver yet |
| `sending` | A receiver is downloading |
| `paused` | A sender or receiver is restarting their connection |
| `delivered` | Final: every byte was passed on |
| `failed` | Final: the copy failed, the size limit was exceeded, or the resume wait or pause limit ran out |
| `cancelled` | Final: the sender left before the end |
| `expired` | Final: no receiver came within 10 minutes |
| `stopped` | Final: the server was shutting down |

## Tests

```sh
go vet ./...
go test ./...
node --test jstest/
```

The tests are in the folders of the code they check: `relay/` for the core and `internet/` for limits, used links and encryption. They cover resume in both directions, disconnects, stalls, upload and rate limits, proxy IP handling, and unsafe file names. They also check that opening the link page leaves the file available, and that QR codes and ZIP archives have the expected byte layout. For encryption, Go opens what the browser code encrypted, and the Node tests check that altered, reordered or cut-off records fail, and that a dropped download reconnects from the last checked record.

## Learning from the code

Hopper is also a project for learning Go. [LEARNING.md](LEARNING.md) starts with the code layout and Part 1, the home network mode, then explains what to read in which order and where each Go idea (packages, interfaces, goroutines, channels, `select`, mutexes, contexts, pipes) appears in the code.

## Roadmap

- [x] **Step 1:** live transfer through the server, on one computer
- [x] **Step 2:** a web page to send and receive, with no install
- [x] **Step 4:** public server limits and an HTTPS deployment guide
- [x] **Step 3:** resume after a dropped connection
- [x] **Step 5:** QR link sharing and used links that survive a restart
- [x] **Step 6:** send several files or a folder as a ZIP
- [x] **Step 7:** end-to-end encryption for transfers sent from the web page
- [x] **Step 8:** home network mode as the default; internet code in its own package

Later: direct device-to-device transfers, and links that still work when the sender is offline.

## License

[MIT](LICENSE)
