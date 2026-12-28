package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
)

// leastPacked is the size under which an answer is one or two packets anyway.
const leastPacked = 1400

// Answer is a content that is written once for everyone. Nobody must change it.
type Answer struct {
	content []byte
	hash    string
	once    sync.Once
	// packed is compressed, or nil if that is useless.
	packed []byte
}

// NewAnswer returns an answer with its hash.
func NewAnswer(content []byte) *Answer {
	sum := sha256.Sum256(content)
	return &Answer{content: content, hash: hex.EncodeToString(sum[:8])}
}

// Hash changes with the content.
func (a *Answer) Hash() string { return a.hash }

// Content is what the answer has.
func (a *Answer) Content() []byte { return a.content }

// Serve sends the content, compressed for those who accept it, or only tells that the client already
// has it. The other headers must be set.
func (a *Answer) Serve(w http.ResponseWriter, r *http.Request) {
	content, etag := a.content, `"`+a.hash+`"`
	w.Header().Add("Vary", "Accept-Encoding")
	if packed := a.pack(r); packed != nil {
		// A strong ETag identifies the bytes, so each form has its own.
		content, etag = packed, `"`+a.hash+`-gzip"`
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("ETag", etag)
	if a.known(r.Header.Get("If-None-Match")) {
		w.Header().Del("Content-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(content) // The client may be gone.
}

// known tells whether the client has the content, in any form. A proxy that compresses the answers adds
// W/ to their ETag.
func (a *Answer) known(etags string) bool {
	for etag := range strings.SplitSeq(etags, ",") {
		etag = strings.Trim(strings.TrimPrefix(strings.TrimSpace(etag), "W/"), `"`)
		if strings.TrimSuffix(etag, "-gzip") == a.hash {
			return true
		}
	}
	return false
}

// pack compresses the content the first time that someone accepts it: most answers of a program with
// many pages change before anyone asks for them.
func (a *Answer) pack(r *http.Request) []byte {
	if len(a.content) < leastPacked || !acceptsGzip(r) {
		return nil
	}
	a.once.Do(func() {
		var b bytes.Buffer
		z, _ := gzip.NewWriterLevel(&b, gzip.BestSpeed) // The level is right,
		_, _ = z.Write(a.content)                       // and a buffer never fails.
		_ = z.Close()
		if b.Len() < len(a.content)*9/10 { // An image is already compressed.
			a.packed = bytes.Clone(b.Bytes())
		}
	})
	return a.packed
}

func acceptsGzip(r *http.Request) bool {
	for _, header := range r.Header.Values("Accept-Encoding") {
		for one := range strings.SplitSeq(header, ",") {
			name, quality, _ := strings.Cut(one, ";")
			if strings.EqualFold(strings.TrimSpace(name), "gzip") {
				_, value, _ := strings.Cut(quality, "=")
				return !strings.HasPrefix(strings.TrimSpace(quality), "q") || strings.Trim(strings.TrimSpace(value), "0.") != ""
			}
		}
	}
	return false
}
