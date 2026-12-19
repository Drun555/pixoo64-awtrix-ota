package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const buildVersion = "1.3"
const httpsPort = 443

// A fresh leaf certificate for this local test server. No key files or CA.
func localCertificate(host netip.Addr) (tls.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	leaf := &x509.Certificate{
		SerialNumber: serial.Add(serial, big.NewInt(1)),
		Subject:      pkix.Name{CommonName: "AWTRIX OTA local test"},
		IPAddresses:  []net.IP{net.IP(host.AsSlice())},
		DNSNames:     []string{"localhost"},
		NotBefore:    now.Add(-time.Hour), NotAfter: now.Add(30 * 24 * time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// Log only known service names. Avoid dumping arbitrary headers, URLs or bodies.
func serviceName(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if slices.Contains(updateDomains, host) {
		return host
	}
	if host == "" {
		return "none"
	}
	return "other"
}

type tlsStats struct {
	auto                    bool
	hello, requests, initOK atomic.Uint64
}

func (s *tlsStats) status() string {
	return fmt.Sprintf(" | TLS ClientHello %d, HTTPS requests %d, HTTPS InitV2 replies %d", s.hello.Load(), s.requests.Load(), s.initOK.Load())
}

func (s *tlsStats) config(cert tls.Certificate) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	cfg.GetConfigForClient = func(ch *tls.ClientHelloInfo) (*tls.Config, error) {
		s.hello.Add(1)
		const aes128 = tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
		offered := slices.Contains(ch.CipherSuites, aes128)
		log.Printf("TLS ClientHello on 443, SNI=%s, ECDHE-RSA-AES128-GCM offered=%t", serviceName(ch.ServerName), offered)
		// Keep TLS 1.3 negotiation intact. Only select this TLS 1.2 suite
		// when the client supports it and the local certificate is RSA.
		if !s.auto && offered {
			selected := cfg.Clone()
			selected.CipherSuites = []uint16{aes128}
			return selected, nil
		}
		return nil, nil
	}
	return cfg
}

func webServer(c *console) *http.Server {
	return &http.Server{Handler: c, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, WriteTimeout: 5 * time.Minute, MaxHeaderBytes: 16384}
}

// Bind both listeners before accepting MQTT clients. A port conflict must
// never leave an apparently functional HTTP-only test running.
type webPair struct {
	plain, secure   *http.Server
	httpLn, httpsLn net.Listener
}

func openWeb(c *console, host netip.Addr, plainPort, securePort uint16) (*webPair, error) {
	cert, err := localCertificate(host)
	if err != nil {
		return nil, fmt.Errorf("local HTTPS certificate: %w", err)
	}
	w := &webPair{plain: webServer(c), secure: webServer(c)}
	w.secure.TLSConfig = c.tls.config(cert)
	w.httpLn, err = net.Listen("tcp4", netip.AddrPortFrom(host, plainPort).String())
	if err != nil {
		return nil, fmt.Errorf("HTTP: %w", err)
	}
	w.httpsLn, err = net.Listen("tcp4", netip.AddrPortFrom(host, securePort).String())
	if err != nil {
		w.httpLn.Close()
		return nil, fmt.Errorf("HTTPS: %w", err)
	}
	return w, nil
}

func (w *webPair) serve() <-chan error {
	done := make(chan error, 2)
	go func() { done <- w.plain.Serve(w.httpLn) }()
	go func() { done <- w.secure.ServeTLS(w.httpsLn, "", "") }()
	return done
}

func (w *webPair) close() {
	w.httpLn.Close()
	w.httpsLn.Close()
	w.plain.Close()
	w.secure.Close()
}

func (w *webPair) shutdown(ctx context.Context) error {
	done := make(chan error, 1)
	go func() { done <- w.secure.Shutdown(ctx) }()
	return errors.Join(w.plain.Shutdown(ctx), <-done)
}
