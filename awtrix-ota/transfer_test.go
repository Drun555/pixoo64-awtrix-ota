package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestFirmwareTLS(t *testing.T) {
	host := netip.MustParseAddr("127.0.0.1")
	payload := bytes.Repeat([]byte{25, 42, 37}, 550513)
	rel, err := newRelease(&image{data: payload, sha256: strings.Repeat("a", 64)}, func() int64 { return 92090 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	c := &console{rel: rel}
	web, err := openWeb(c, host, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer web.close()
	web.serve()
	root, err := x509.ParseCertificate(web.secure.TLSConfig.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	const aes = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
	const chacha = tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256
	for _, tc := range []struct {
		v        uint16
		offer    []uint16
		expected uint16
	}{
		{tls.VersionTLS12, []uint16{chacha, aes}, aes},
		{tls.VersionTLS12, []uint16{chacha}, chacha},
		{tls.VersionTLS13, nil, 0},
	} {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tc.v, MaxVersion: tc.v, CipherSuites: tc.offer}}
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, err := client.Get("https://" + web.httpsLn.Addr().String() + rel.filePath)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		client.CloseIdleConnections()
		if err != nil || resp.StatusCode != 200 || int(resp.ContentLength) != len(payload) || len(resp.TransferEncoding) != 0 || !bytes.Equal(raw, payload) {
			t.Fatalf("download: %v, got %d", err, len(raw))
		}
		if resp.TLS.Version != tc.v || (tc.expected != 0 && resp.TLS.CipherSuite != tc.expected) {
			t.Fatalf("unexpected TLS result %s", tls.CipherSuiteName(resp.TLS.CipherSuite))
		}
	}
}

type blockRecorder struct {
	*httptest.ResponseRecorder
	maxWrite, flushes, fail int
}

func (r *blockRecorder) Write(b []byte) (int, error) {
	r.maxWrite = max(r.maxWrite, len(b))
	return r.ResponseRecorder.Write(b)
}
func (r *blockRecorder) FlushError() error {
	r.flushes++
	if r.flushes == r.fail {
		return errors.New("test disconnect")
	}
	return nil
}

func TestFirmwareBlock(t *testing.T) {
	data := bytes.Repeat([]byte{1}, 16385)
	for _, size := range []int{1024, 4096, 16384, 0} {
		w := &blockRecorder{ResponseRecorder: httptest.NewRecorder()}
		if !writeFirmwareHTTPS(w, data, size) || !bytes.Equal(w.Body.Bytes(), data) {
			t.Fatal(size)
		}
		if size != 0 && (w.maxWrite > size || w.flushes != (len(data)+size-1)/size) {
			t.Fatal(size, w.maxWrite, w.flushes)
		}
		if size == 0 && w.flushes != 0 {
			t.Fatal("unexpected flush")
		}
	}
	w := &blockRecorder{ResponseRecorder: httptest.NewRecorder(), fail: 2}
	if writeFirmwareHTTPS(w, data, 4096) || w.Body.Len() != 8192 {
		t.Fatal("flush error not propagated")
	}
	for _, bad := range []string{"-1", "1", "16385"} {
		if err := run([]string{"--https-block", bad, "--init-only", "--host-ip", "127.0.0.1"}, io.Discard); err == nil || !strings.Contains(err.Error(), "--https-block") {
			t.Fatal(bad)
		}
	}
}

func TestTransferLog(t *testing.T) {
	var buf bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(saved)
	c := &console{}
	for _, query := range []string{"x=1", "x=2"} {
		req := httptest.NewRequest("GET", "https://fin.divoom-gz.com/user-secret/pic.gif?"+query, nil)
		c.ServeHTTP(httptest.NewRecorder(), req)
	}
	got := buf.String()
	if strings.Contains(got, "user-secret") || strings.Contains(got, "x=") || strings.Count(got, c.routeName("/user-secret/pic.gif")) != 2 || strings.Count(got, "status=404") != 2 {
		t.Fatal(got)
	}
}
