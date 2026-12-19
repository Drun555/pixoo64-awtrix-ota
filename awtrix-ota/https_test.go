package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLocalHTTPS(t *testing.T) {
	for _, name := range []string{"appin.divoom-gz.com", "appusa.divoom-gz.com"} {
		if serviceName(name+":443") != name {
			t.Fatal(name)
		}
	}
	if slices.Contains(updateDomains, "api.country.is") {
		t.Fatal("unrelated domain")
	}
	host := netip.MustParseAddr("127.0.0.1")
	c := &console{discovery: &discovery{addr: host}, device: host, restrict: true}
	web, err := openWeb(c, host, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer web.close()
	done := web.serve()
	root, err := x509.ParseCertificate(web.secure.TLSConfig.Certificates[0].Certificate[0])
	if err != nil || root.IsCA {
		t.Fatal("invalid local leaf certificate", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	origin := "https://" + web.httpsLn.Addr().String()
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, ServerName: "localhost"}}
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	fetch := func(method, path, payload string, code int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "appusa.divoom-gz.com"
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != code || resp.TLS == nil || !resp.TLS.HandshakeComplete || len(resp.TLS.VerifiedChains) == 0 {
			t.Fatal(resp.StatusCode, err)
		}
		return data
	}
	for _, method := range []string{"GET", "POST"} {
		data := fetch(method, initPath, sampleInit, 200)
		var r initReply
		if json.Unmarshal(data, &r) != nil || r.IP != host.String() || r.PacketFlag != 123 || r.DeviceID != 47 || bytes.Contains(data, []byte("never-echo")) {
			t.Fatal(string(data))
		}
	}
	fetch("POST", initPath, "{}", 400)
	c.paused.Store(true)
	fetch("GET", initPath, sampleInit, 503)
	c.paused.Store(false)
	fetch("GET", defaultManifest, "", 404)
	fetch("GET", "/fw/test.bin", "", 404)
	if c.tls.hello.Load() < 1 || c.tls.requests.Load() != 6 || c.tls.initOK.Load() != 2 || c.discovery.sent.Load() != 2 {
		t.Fatal(c.tls.status())
	}
	var log bytes.Buffer
	c.run(strings.NewReader("release\nstatus\n"), &log, func() {})
	if !strings.Contains(log.String(), "Initialization only") || !strings.Contains(log.String(), "HTTPS InitV2 replies 2") {
		t.Fatal(log.String())
	}
	drain, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := web.shutdown(drain); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != http.ErrServerClosed {
				t.Fatal(err)
			}
		case <-drain.Done():
			t.Fatal("web server did not stop")
		}
	}
}

func TestHTTPSRequired(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if w, err := openWeb(&console{}, netip.MustParseAddr("127.0.0.1"), 0, ln.Addr().(*net.TCPAddr).AddrPort().Port()); err == nil {
		w.close()
		t.Fatal("started without HTTPS")
	}
}
