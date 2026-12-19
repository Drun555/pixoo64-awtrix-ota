package main

import (
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"strings"
	"time"
)

const defaultHTTPSBlock = 4096

// Never put query strings, unrecognized path components or headers in logs.
// A short identifier groups repeated requests for the same unknown resource.
func (c *console) routeName(p string) string {
	switch {
	case p == initPath:
		return initCommand
	case c.rel != nil && p == c.rel.filePath:
		return "firmware"
	case c.rel != nil && p == c.rel.manifestPath:
		return "manifest"
	}
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case ".bin", ".json", ".gif", ".jpg", ".png", ".webp", ".zip", ".tar", ".gz", ".txt", ".dat":
	default:
		ext = ""
	}
	key := sha256.Sum256([]byte(p))
	return fmt.Sprintf("other%s id=%x", ext, key[:5])
}

type responseLog struct {
	http.ResponseWriter
	id uint64
}

func (l *responseLog) Unwrap() http.ResponseWriter { return l.ResponseWriter }
func (l *responseLog) WriteHeader(code int) {
	log.Printf("HTTPS #%d status=%d", l.id, code)
	l.ResponseWriter.WriteHeader(code)
}

func (c *console) logHTTPS(w http.ResponseWriter, r *http.Request) http.ResponseWriter {
	id := c.tls.requests.Add(1)
	method := r.Method
	switch method {
	case "GET", "HEAD", "POST":
	default:
		method = "other"
	}
	log.Printf("HTTPS #%d %s host=%s route=%s protocol=%s cipher=%s range=%t", id, method, serviceName(r.Host), c.routeName(r.URL.Path), tls.VersionName(r.TLS.Version), tls.CipherSuiteName(r.TLS.CipherSuite), r.Header.Get("Range") != "")
	return &responseLog{w, id}
}

// Explicit Content-Length is set before this function. Bound application writes
// and flush through net/http without switching to HTTP chunked transfer coding.
func writeFirmwareHTTPS(w http.ResponseWriter, data []byte, block int) bool {
	var id uint64
	if logged, ok := w.(*responseLog); ok {
		id = logged.id
	}
	start := time.Now()
	next := start.Add(10 * time.Second)
	total := len(data)
	sent := 0
	report := func(state string) {
		d := time.Since(start)
		log.Printf("HTTPS #%d firmware %s, wrote %d/%d bytes, elapsed=%.2fs, rate=%.1f KiB/s, block=%d", id, state, sent, total, d.Seconds(), float64(sent)/1024/max(d.Seconds(), 0.001), block)
	}
	ctl := http.NewResponseController(w)
	for sent < total {
		end := total
		if block > 0 {
			end = min(sent+block, total)
		}
		n, err := w.Write(data[sent:end])
		sent += n
		if err == nil && sent != end {
			err = io.ErrShortWrite
		}
		if err == nil && block > 0 {
			err = ctl.Flush()
		}
		if err != nil {
			report("interrupted")
			log.Printf("HTTPS #%d write error: %v", id, err)
			return false
		}
		if sent < total && time.Now().After(next) {
			report("progress")
			next = time.Now().Add(10 * time.Second)
		}
	}
	report("complete")
	return true
}
