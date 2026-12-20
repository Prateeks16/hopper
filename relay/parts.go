package relay

// Only the internet mode uses this file. Encrypted files are sent in parts of
// about 16 MiB, because a browser can encrypt only what it holds in memory. On
// a home network files are sent whole and unencrypted, and nothing here runs.

import (
	"net/http"
	"strings"
)

const (
	metaHeader        = "Hopper-Meta"
	maxMetaSize       = 1024
	encryptedFileName = "hopper-encrypted.bin"
)

type uploadSpan struct {
	offset, length int64
	total          int64 // set only for Content-Range uploads
	meta           string
}

func (s uploadSpan) isPart() bool { return s.total > 0 }

// Content-Length tells us how big this PUT is. Content-Range tells us where
// the PUT belongs in the complete file. Its end byte is inclusive.
func partSpan(header http.Header, length int64) (uploadSpan, bool) {
	values := header.Values("Content-Range")
	if len(values) != 1 {
		return uploadSpan{}, false
	}
	text, unit := strings.CutPrefix(values[0], "bytes ")
	bounds, totalText, slash := strings.Cut(text, "/")
	startText, endText, dash := strings.Cut(bounds, "-")
	start, startOK := byteOffset(startText)
	end, endOK := byteOffset(endText)
	total, totalOK := byteOffset(totalText)
	if !unit || !slash || !dash || !startOK || !endOK || !totalOK ||
		start > end || end >= total || length != end-start+1 {
		return uploadSpan{}, false
	}
	return uploadSpan{offset: start, length: length, total: total}, true
}

// The presence of Hopper-Meta marks the transfer as encrypted. The relay
// limits the header but leaves decoding and authentication to the receiver.
func uploadMetadata(header http.Header) (string, bool) {
	values := header.Values(metaHeader)
	if len(values) == 0 {
		return "", true
	}
	return values[0], len(values) == 1 && len(values[0]) > 0 && len(values[0]) <= maxMetaSize
}

func (rl *Relay) handlePart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	span, validSpan := partSpan(r.Header, r.ContentLength)
	keyHash, validKey := hashResumeKey(r.Header.Get(resumeKeyHeader))
	number, validNumber := uploadNumber(r.Header.Values(uploadAttemptHeader))
	meta, validMeta := uploadMetadata(r.Header)
	span.meta = meta
	code, message := 0, ""
	switch {
	case !r.ProtoAtLeast(1, 1):
		code, message = http.StatusHTTPVersionNotSupported, needHTTP11
	case !validID.MatchString(id):
		code, message = http.StatusBadRequest, badID
	case !validSpan || r.URL.Query().Has("offset"):
		code, message = http.StatusBadRequest, "invalid Content-Range or Content-Length"
	case !validNumber || !validMeta:
		code, message = http.StatusBadRequest, "invalid upload attempt number or encrypted metadata"
	case !validKey:
		code, message = http.StatusConflict, "a part upload needs the original resume key"
	default:
		// Only a continuation that proves it belongs to an existing transfer
		// skips the hourly quota. A large file may need hundreds of parts.
		if attempt := rl.resumeUpload(r.Context(), id, keyHash, span, number); attempt != nil {
			sent, err := rl.sendBody(w, r, attempt)
			replyToSender(w, sent, err)
			return
		}
	}
	if !rl.allow("upload", w, r) {
		return
	}
	if code != 0 {
		refuseUpload(w, message, code)
		return
	}
	if span.offset != 0 {
		refuseUpload(w, "this upload cannot resume at the requested offset", http.StatusConflict)
		return
	}
	rl.startUpload(w, r, id, keyHash, true, number, span)
}
