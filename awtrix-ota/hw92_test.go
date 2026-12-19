package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"
)

func TestUpdateDomainsIncludeRegionalHosts(t *testing.T) {
	for _, want := range []string{"app.divoom-gz.com", "appin.divoom-gz.com", "appusa.divoom-gz.com", "f.divoom-gz.com", "fin.divoom-gz.com"} {
		if !slices.Contains(updateDomains, want) {
			t.Errorf("updateDomains %v missing %q", updateDomains, want)
		}
	}
}

func TestDiscoveryAssignsDeviceIDWhenZero(t *testing.T) {
	d := &discovery{addr: netip.MustParseAddr("10.2.3.2")}
	rec := httptest.NewRecorder()
	body := `{"Command":"Device/InitV2","DeviceType":"Divoom","DeviceId":0,"ServerType":1,"PacketFlag":7}`
	req := httptest.NewRequest(http.MethodPost, initPath, strings.NewReader(body))
	d.serve(rec, req, time.Unix(1797321600, 0).UTC())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var reply map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply["DeviceId"] != float64(defaultDeviceID) {
		t.Fatalf("DeviceId = %v, want %d", reply["DeviceId"], defaultDeviceID)
	}
}

func TestMQTTAcceptsRetainedLastWill(t *testing.T) {
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))

	// MQTT 3.1.1 CONNECT with CleanSession=1, WillFlag=1, WillRetain=1 (flags=0x26).
	var payload []byte
	payload = append(payload, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x26, 0x00, 0x1e)
	payload = append(payload, 0x00, 0x03, 'p', 'i', 'x')      // client ID
	payload = append(payload, 0x00, 0x04, 'w', 'i', 'l', 'l') // will topic
	payload = append(payload, 0x00, 0x03, 'o', 'f', 'f')      // will message
	pkt := append([]byte{0x10}, encLen(len(payload))...)
	pkt = append(pkt, payload...)
	exchange(t, c, string(pkt), "\x20\x02\x00\x00")
	c.Close() // Drop TCP without MQTT DISCONNECT to trigger the Will.
	// This broker accepts the next connection only after processing the drop.
	next, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.SetDeadline(time.Now().Add(3 * time.Second))
	exchange(t, next, string(pkt), "\x20\x02\x00\x00")
	if len(b.hook.server.Topics.Messages("will")) != 0 {
		t.Fatal("Will payload retained across sessions")
	}
}

func TestMQTTPubrecBurstPacing(t *testing.T) {
	h := &deviceHook{pubrecDelay: 25 * time.Millisecond}
	if !h.Provides(mqtt.OnPacketEncode) {
		t.Fatal("deviceHook must provide OnPacketEncode")
	}
	pubrec := packets.Packet{FixedHeader: packets.FixedHeader{Type: packets.Pubrec}, PacketID: 1}
	start := time.Now()
	got := h.OnPacketEncode(nil, pubrec)
	firstDur := time.Since(start)
	if got.PacketID != 1 || firstDur < 20*time.Millisecond {
		t.Fatalf("first PUBREC took %s (expected >= 20ms)", firstDur)
	}
	start = time.Now()
	h.OnPacketEncode(nil, pubrec)
	secondDur := time.Since(start)
	if secondDur >= 20*time.Millisecond {
		t.Fatalf("second PUBREC in same burst took %s (expected immediate)", secondDur)
	}
	h.OnSessionEstablished(nil, packets.Packet{ProtocolVersion: 4})
	if !h.lastPubrec.IsZero() {
		t.Fatal("PUBREC burst carried over to a new connection")
	}
}

func TestPushUpdateOnConnectWithoutDivoomAppBin(t *testing.T) {
	var reported atomic.Int64
	sha256Hex := strings.Repeat("ab", 32)
	sha1Hex := strings.Repeat("cd", 20)
	rel, err := newRelease(&image{data: []byte("image"), sha256: sha256Hex, sha1: sha1Hex}, versionFrom(&reported), "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	b.hook.pubrecDelay = 0

	c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))

	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01p"
	exchange(t, c, connect, "\x20\x02\x00\x00")
	// Subscribe only to the two topics observed on real FW 92078 (no DivoomAppBin).
	exchange(t, c, subscribePacket(1, "divoom/2/123456/get", "divoom/2/DeviceHeart"), "\x90\x04\x00\x01\x00\x00")

	// Send Device/Connect (QoS 1).
	msg := `{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":92,"Software":92078}`
	body := "\x00\x01t\x00\x02" + msg
	pkt := append([]byte{0x32}, encLen(len(body))...)
	pkt = append(pkt, body...)
	if _, err := c.Write(pkt); err != nil {
		t.Fatal(err)
	}

	var gotPayload []byte
	gotPuback := false
	for gotPayload == nil || !gotPuback {
		typ, topic, p := readPacket(t, c)
		switch {
		case typ == packets.Puback:
			gotPuback = true
		case typ == packets.Publish && topic == "divoom/2/123456/get":
			gotPayload = p
		default:
			t.Fatalf("unexpected packet: type=%d topic=%q", typ, topic)
		}
	}

	var push map[string]any
	if err := json.Unmarshal(gotPayload, &push); err != nil {
		t.Fatal(err)
	}
	if push["Command"] != "Sys/PushUpdate" ||
		push["DeviceId"] != float64(123456) ||
		push["Hardware"] != float64(92) ||
		push["Software"] != float64(92079) ||
		push["FileId"] != "fw/"+sha256Hex+".bin" ||
		push["Sha1"] != sha1Hex ||
		push["TarFileId"] != "" ||
		push["TarSha1"] != "" {
		t.Fatalf("unexpected Sys/PushUpdate payload: %s", gotPayload)
	}
}

func TestPushUpdateRespectsHardwareConfirmation(t *testing.T) {
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, versionFrom(&reported), "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	b.hook.pubrecDelay = 0
	b.hook.ask = func(string) bool { return false }

	c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))

	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01p"
	exchange(t, c, connect, "\x20\x02\x00\x00")
	exchange(t, c, subscribePacket(1, "divoom/2/123456/get"), "\x90\x03\x00\x01\x00")

	msg := `{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":91,"Software":92078}`
	body := "\x00\x01t\x00\x02" + msg
	pkt := append([]byte{0x32}, encLen(len(body))...)
	pkt = append(pkt, body...)
	exchange(t, c, string(pkt), "\x40\x02\x00\x02")
	if b.hook.snapshot().offers != 0 {
		t.Fatalf("expected 0 offers after hardware refusal, got %d", b.hook.snapshot().offers)
	}
}
