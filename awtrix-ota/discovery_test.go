package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleInit = `{"Command":"Device/InitV2","DeviceType":"Divoom","DeviceId":47,"ServerType":1,"PacketFlag":123,"IP":"192.168.3.8","DeviceToken":"never-echo","DeviceMacAddr":"private-mac"}`

func TestDiscoveryOptions(t *testing.T) {
	// --host-ip принимает только конкретный локальный IPv4 без порта и схемы.
	for _, value := range []string{"", "x", "0.0.0.0", "1.2.3.4", "203.0.113.1", "255.255.255.255", "::1", "10.2.3.2:1883", "mqtt://10.2.3.2"} {
		if _, err := hostAddress(value); err == nil {
			t.Errorf("host-address accepted %q", value)
		}
	}
	host := netip.MustParseAddr("10.2.3.1")
	for _, value := range []string{"bad", "127.0.0.1", "8.8.8.8", "10.2.3.2:1883"} {
		if _, err := deviceAddress(value, host); err == nil {
			t.Errorf("device-address accepted %q", value)
		}
	}
	if ip, err := hostAddress("10.2.3.2"); err != nil || ip.String() != "10.2.3.2" {
		t.Fatal(ip, err)
	}
}

func TestDiscoveryClock(t *testing.T) {
	for offset, expected := range map[int]string{
		0: "GMT0", 4 * 3600: "GMT-4", -7 * 3600: "GMT+7", 19800: "GMT-5:30", -12600: "GMT+3:30",
	} {
		now := time.Unix(1797321600, 0).In(time.FixedZone("test", offset))
		d := &discovery{addr: netip.MustParseAddr("10.2.3.2")}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, initPath, strings.NewReader(sampleInit))
		d.serve(rec, req, now)
		var obj map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
			t.Fatal(err)
		}
		if obj["UTCTime"] != float64(now.Unix()) || obj["TimeZone"] != float64(offset) || obj["TimeZoneCode"] != expected {
			t.Errorf("unexpected clock %+v", obj)
		}
	}
}

func TestDiscoveryHTTP(t *testing.T) {
	var logs bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(saved)
	device := netip.MustParseAddr("10.2.3.5")
	d := &discovery{addr: netip.MustParseAddr("10.2.3.2")}
	c := &console{device: device, restrict: true, discovery: d, mqtt: &deviceHook{}, rel: &release{}}
	access := func(verb, source, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(verb, initPath, strings.NewReader(payload))
		req.RemoteAddr = source
		req.Header.Set("X-Forwarded-For", device.String())
		rec := httptest.NewRecorder()
		c.ServeHTTP(rec, req)
		return rec
	}
	const peer = "10.2.3.5:4096"
	for _, tc := range []struct {
		method, addr, body string
		code               int
	}{
		{"HEAD", peer, "", 405},
		{"GET", peer, "", 400},
		{"GET", "10.2.3.6:5555", sampleInit, 403},
		{"POST", "10.2.3.6:5555", sampleInit, 403},
		{"POST", "127.0.0.1:5555", sampleInit, 403},
		{"POST", "bad", sampleInit, 403},
		{"POST", peer, "{}", 400},
		{"POST", peer, sampleInit + "{}", 400},
		{"POST", peer, strings.Replace(sampleInit, "Divoom", "Other", 1), 400},
		{"POST", peer, strings.Replace(sampleInit, initCommand, "Other", 1), 400},
		{"POST", peer, strings.Repeat("x", 16385), 413},
	} {
		if got := access(tc.method, tc.addr, tc.body); got.Code != tc.code {
			t.Errorf("%s from %s got %d want %d", tc.method, tc.addr, got.Code, tc.code)
		}
	}
	c.paused.Store(true)
	if result := access("POST", peer, sampleInit); result.Code != 503 || d.sent.Load() != 0 {
		t.Fatal("pause or failure accounted as a successful response")
	}
	c.paused.Store(false)
	ok := access("GET", peer, sampleInit)
	if ok.Code != 200 || ok.Header().Get("Content-Type") != "application/json" ||
		ok.Header().Get("Content-Length") != strconv.Itoa(ok.Body.Len()) || ok.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(ok.Code, ok.Header())
	}
	var obj map[string]any
	if err := json.Unmarshal(ok.Body.Bytes(), &obj); err != nil {
		t.Fatal(err)
	}
	if obj["Command"] != initCommand || obj["ReturnCode"] != float64(0) || obj["IP"] != "10.2.3.2" ||
		obj["DeviceId"] != float64(47) || obj["PacketFlag"] != float64(123) || obj["ServerType"] != float64(1) {
		t.Fatal("wrong broker or request correlation", obj)
	}
	for _, key := range []string{"Port", "DeviceToken", "DeviceMacAddr", "DeviceAutoUpdate", "FileId", "Version", "Sha1"} {
		if _, ok := obj[key]; ok {
			t.Errorf("unrelated field %q", key)
		}
	}
	var status bytes.Buffer
	c.run(strings.NewReader("status\n"), &status, func() {})
	for _, marker := range []string{"never-echo", "private-mac", "192.168.3.8"} {
		if strings.Contains(ok.Body.String()+status.String()+logs.String(), marker) {
			t.Error("unexpected private input in response, status or logs")
		}
	}
	if !strings.Contains(status.String(), "InitV2 replies 1, broker for Pixoo 10.2.3.2:1883") ||
		c.manifests.Load() != 0 || c.files.Load() != 0 || c.mqtt.snapshot().checks != 0 {
		t.Fatal(status.String())
	}
	c.discovery = nil
	if result := access("POST", peer, sampleInit); result.Code != 405 {
		t.Fatal("endpoint should be disabled")
	}
}

func TestDiscoveryConcurrentStatus(t *testing.T) {
	c := &console{device: netip.MustParseAddr("127.0.0.1"),
		discovery: &discovery{addr: netip.MustParseAddr("127.0.0.2")}}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", initPath, strings.NewReader(sampleInit))
			req.RemoteAddr = "127.0.0.1:80"
			c.ServeHTTP(httptest.NewRecorder(), req)
			c.run(strings.NewReader("status\n"), &bytes.Buffer{}, func() {})
		}()
	}
	wg.Wait()
	if c.discovery.sent.Load() != 24 {
		t.Fatal("incorrect number of responses")
	}
}
