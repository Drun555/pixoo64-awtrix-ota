package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mochi-mqtt/server/v2/packets"
)

func TestBrokerOptions(t *testing.T) {
	for _, cfg := range []brokerConfig{
		{address: "0.0.0.0:1883"},
		{address: "1.2.3.4:1883"},
		{address: "host:1883"},
		{address: "10.1.1.1:1883", device: "8.8.8.8"},
		{address: "10.1.1.1:1883", device: "127.0.0.1"},
	} {
		if _, err := cfg.validate(); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
	// Без --device-ip брокер принимает любой локальный узел.
	for _, cfg := range []brokerConfig{
		{address: "127.0.0.1:1883"},
		{address: "10.1.1.1:1883", device: "10.1.1.2"},
	} {
		if _, err := cfg.validate(); err != nil {
			t.Errorf("rejected %+v: %v", cfg, err)
		}
	}
}

func exchange(t *testing.T, c net.Conn, request, response string) {
	t.Helper()
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(response))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != response {
		t.Fatalf("got %x, expected %x", buf, response)
	}
}

// readPacket читает один пакет и возвращает его тип, а для PUBLISH — тему и
// полезную нагрузку. Порядок PUBLISH и SUBACK на проводе не фиксирован:
// mochi кладёт предложения в канал outbound клиента, а SUBACK пишет прямо.
func readPacket(t *testing.T, c net.Conn) (typ byte, topic string, body []byte) {
	t.Helper()
	var h [1]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		t.Fatal(err)
	}
	typ = h[0] >> 4
	var rem, shift int
	for {
		var b [1]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			t.Fatal(err)
		}
		rem += int(b[0]&0x7f) << shift
		shift += 7
		if b[0]&0x80 == 0 {
			break
		}
	}
	body = make([]byte, rem)
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatal(err)
	}
	if typ == packets.Publish {
		tl := int(body[0])<<8 | int(body[1])
		topic = string(body[2 : 2+tl])
		body = body[2+tl:]
	}
	return
}

// expectOffer читает пакеты до PUBLISH на offerTopic; попутно ждёт SUBACK на
// указанный идентификатор пакета и отвергает всё постороннее.
func expectOffer(t *testing.T, c net.Conn, pid uint16, codes ...byte) []byte {
	t.Helper()
	var payload []byte
	gotAck := false
	for payload == nil || !gotAck {
		typ, topic, body := readPacket(t, c)
		switch {
		case typ == packets.Publish && topic == offerTopic:
			payload = body
		case typ == packets.Suback:
			want := append([]byte{byte(pid >> 8), byte(pid)}, codes...)
			if !bytes.Equal(body, want) {
				t.Fatalf("SUBACK %v, ожидался %v", body, want)
			}
			gotAck = true
		default:
			t.Fatalf("неожиданный пакет: тип %d, топик %q", typ, topic)
		}
	}
	return payload
}

// encLen кодирует остаточную длину в varint-формате MQTT.
func encLen(n int) []byte {
	var out []byte
	for {
		b := byte(n % 0x80)
		n /= 0x80
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			return out
		}
	}
}

func subscribePacket(pid uint16, filters ...string) string {
	body := []byte{byte(pid >> 8), byte(pid)}
	for _, f := range filters {
		body = append(body, byte(len(f)>>8), byte(len(f)))
		body = append(body, f...)
		body = append(body, 0) // QoS 0
	}
	return string([]byte{0x82}) + string(encLen(len(body))) + string(body)
}

func subackPacket(pid uint16, codes ...byte) string {
	body := append([]byte{byte(pid >> 8), byte(pid)}, codes...)
	return string([]byte{0x90}) + string(encLen(len(body))) + string(body)
}

func TestMQTT(t *testing.T) {
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return reported.Load() + 1 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	// Аутентификации нет: рамка приходит со своим MAC и DeviceToken, любые
	// учётные данные принимаются (CONNACK 0).
	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01"
	c := dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	exchange(t, c, "\x82\x06\x00\x01\x00\x01t\x00", "\x90\x03\x00\x01\x00")
	for _, msg := range []string{
		"invalid",
		`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"other"}`,
		`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"Divoom"}`,
	} {
		body := "\x00\x01t\x00\x02" + msg
		exchange(t, c, string([]byte{0x32, byte(len(body))})+body, "\x40\x02\x00\x02")
		// If a publication was relayed back to the subscribed client this would fail.
		exchange(t, c, "\xc0\x00", "\xd0\x00")
	}
	st := b.hook.snapshot()
	if !st.online || st.sessions != 1 || st.checks != 1 || st.lastCheck.IsZero() || st.subscriptions != 1 || st.publications != 3 {
		t.Fatalf("%+v", st)
	}
	// The check triggers exactly one offer publication; the test client is
	// subscribed to "t", not to the offer topic, so nothing is relayed to it.
	if st.offers != 1 || st.offerErrors != 0 || st.offerSubs != 0 {
		t.Fatalf("%+v", st)
	}
	if st.last.ack != "PUBACK" || st.last.sent != 0 || st.last.protocol != 4 {
		t.Fatal(st.describeCheck())
	}
	exchange(t, c, "\xe0\x00", "")
	c.Close()
	exchange(t, dial(), connect+"p", "\x20\x02\x00\x00")
}

func TestSubscribeOffer(t *testing.T) {
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return 92079 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01"
	c := dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	// Рамка шлёт один SUBSCRIBE со всеми темами (0x40131640…0x4013169f),
	// поэтому DivoomAppBin может прийти раньше темы с номером — предложение
	// всё равно отправляется, номер берётся из любого фильтра пакета.
	exchange(t, c, subscribePacket(1, "DivoomApp", "DivoomAppBin", "divoom/2/12345/get"), "")
	payload := expectOffer(t, c, 1, 0, 0, 0)
	var offer map[string]any
	if err := json.Unmarshal(payload, &offer); err != nil {
		t.Fatal(err)
	}
	if offer["DeviceId"] != float64(12345) || offer["Version"] != float64(92079) {
		t.Fatalf("%s", payload)
	}
	if wantFile := "fw/" + strings.Repeat("ab", 32) + ".bin"; offer["FileId"] != wantFile || offer["Sha1"] != strings.Repeat("cd", 20) {
		t.Fatalf("%s", payload)
	}
	// Повторная подписка того же сеанса не даёт второго предложения.
	exchange(t, c, subscribePacket(2, "DivoomAppBin"), subackPacket(2, 0))
	// PINGREQ/PINGRESP убеждается, что лишних пакетов не было.
	exchange(t, c, "\xc0\x00", "\xd0\x00")
	exchange(t, c, "\xe0\x00", "")
	c.Close()
	// Новый сеанс без темы с номером предложения не получает.
	c = dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	exchange(t, c, subscribePacket(1, "DivoomAppBin"), subackPacket(1, 0))
	exchange(t, c, "\xc0\x00", "\xd0\x00")
	// Номер пришёл позже — предложение отправляется уже с ним.
	exchange(t, c, subscribePacket(2, "divoom/2/777/get"), "")
	payload = expectOffer(t, c, 2, 0)
	var offer2 map[string]any
	if err := json.Unmarshal(payload, &offer2); err != nil {
		t.Fatal(err)
	}
	if offer2["DeviceId"] != float64(777) {
		t.Fatalf("%s", payload)
	}
	st := b.hook.snapshot()
	if st.offers != 2 || st.offerErrors != 0 || st.sessions != 2 || st.subscriptions != 6 {
		t.Fatalf("%+v", st)
	}
}

func TestUpdateOffer(t *testing.T) {
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return 92079 }, "http://127.0.0.1:8080", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	body, err := buildUpdateOffer(rel, json.RawMessage("12345"), json.RawMessage("7"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["Command"] != "FileV2/GetUpdateFileV3" || got["DeviceType"] != "Divoom" {
		t.Fatalf("%s", body)
	}
	if got["DeviceId"] != float64(12345) || got["PacketFlag"] != float64(7) {
		t.Fatalf("%s", body)
	}
	if got["Version"] != float64(92079) || got["Sha1"] != strings.Repeat("cd", 20) {
		t.Fatalf("%s", body)
	}
	// Задача скачивания склеивает зашитую базу с FileId, поэтому путь
	// должен быть относительным и указывать на раздаваемый файл.
	if want := "fw/" + strings.Repeat("ab", 32) + ".bin"; got["FileId"] != want {
		t.Fatalf("%s", body)
	}
	if _, ok := got["UTCTime"]; ok {
		t.Fatalf("UTCTime должен отсутствовать: %s", body)
	}
	if _, ok := got["ReturnCode"]; ok {
		t.Fatalf("ReturnCode должен отсутствовать: %s", body)
	}
	body, err = buildUpdateOffer(rel, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got2 map[string]any
	if err = json.Unmarshal(body, &got2); err != nil {
		t.Fatal(err)
	}
	if _, ok := got2["DeviceId"]; ok {
		t.Fatalf("пустой DeviceId должен отсутствовать: %s", body)
	}
	if _, ok := got2["PacketFlag"]; ok {
		t.Fatalf("пустой PacketFlag должен отсутствовать: %s", body)
	}
}

func TestVersionFromConnect(t *testing.T) {
	// Рамка сообщает свою версию в Device/Connect; предложение получает
	// номер больше этой версии, а не минимум 92079.
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, versionFrom(&reported), "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := rel.version(); got != minReleaseVersion {
		t.Fatalf("до подключения версия %d, ожидался %d", got, minReleaseVersion)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01"
	c := dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	// Device/Connect рамки: Hardware=92, Software=95000 (0x40113263, id 0).
	msg := `{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":92,"Software":95000}`
	body := "\x00\x01t\x00\x02" + msg
	exchange(t, c, string([]byte{0x32, byte(len(body))})+body, "\x40\x02\x00\x02")
	exchange(t, c, subscribePacket(1, "DivoomAppBin", "divoom/2/42/get"), "")
	payload := expectOffer(t, c, 1, 0, 0)
	var offer map[string]any
	if err := json.Unmarshal(payload, &offer); err != nil {
		t.Fatal(err)
	}
	if offer["Version"] != float64(95001) {
		t.Fatalf("%s", payload)
	}
	// Повторное сообщение со старой версией номер не уменьшает.
	msg = `{"Command":"Device/ConnectApp","DeviceType":"Divoom","Software":90000}`
	body = "\x00\x01t\x00\x03" + msg
	exchange(t, c, string([]byte{0x32, byte(len(body))})+body, "\x40\x02\x00\x03")
	if got := rel.version(); got != 95001 {
		t.Fatalf("после ConnectApp версия %d", got)
	}
}

func TestRememberHardware(t *testing.T) {
	h := &deviceHook{}
	h.rememberStatus(packets.Packet{Payload: []byte(`{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":91,"Software":95000}`)})
	if h.hardware.Load() != 91 {
		t.Fatalf("ревизия = %d", h.hardware.Load())
	}
	// Ревизия может прийти строкой с числом.
	h2 := &deviceHook{}
	h2.rememberStatus(packets.Packet{Payload: []byte(`{"Hardware":"92"}`)})
	if h2.hardware.Load() != 92 {
		t.Fatalf("ревизия (строка) = %d", h2.hardware.Load())
	}
	// Мусор не затирает уже известную ревизию.
	h.rememberStatus(packets.Packet{Payload: []byte(`{"Hardware":"abc"}`)})
	if h.hardware.Load() != 91 {
		t.Fatalf("ревизия после мусора = %d", h.hardware.Load())
	}
}

func TestConfirmHardware(t *testing.T) {
	// Проверенная ревизия — без вопросов.
	h := &deviceHook{}
	h.hardware.Store(testedHardware)
	if !h.confirmHardware() {
		t.Fatal("проверенная ревизия должна проходить без вопроса")
	}
	// Неизвестная ревизия тоже не блокирует предложение.
	if hu := (&deviceHook{}); !hu.confirmHardware() {
		t.Fatal("неизвестная ревизия не должна блокировать предложение")
	}
	// Несовпадение без способа спросить — предложение не отправляется.
	hm := &deviceHook{}
	hm.hardware.Store(91)
	if hm.confirmHardware() {
		t.Fatal("без консоли предложение при несовпадении не отправляется")
	}
	// Несовпадение с подтверждением оператора: вопрос содержит обе ревизии
	// и предупреждение о брике капсом.
	var asked string
	ha := &deviceHook{}
	ha.hardware.Store(91)
	ha.ask = func(q string) bool { asked = q; return true }
	if !ha.confirmHardware() {
		t.Fatal("подтверждение y должно пропускать предложение")
	}
	for _, want := range []string{"91", "92", "RISK OF BRICKING", "[y/n]"} {
		if !strings.Contains(asked, want) {
			t.Fatalf("вопрос без %q: %q", want, asked)
		}
	}
	// Отказ оператора блокирует предложение.
	hn := &deviceHook{}
	hn.hardware.Store(77)
	hn.ask = func(string) bool { return false }
	if hn.confirmHardware() {
		t.Fatal("отказ оператора должен блокировать предложение")
	}
}

func TestAskHardware(t *testing.T) {
	// Вопрос печатается, ответ оператора возвращается.
	var out bytes.Buffer
	c := &console{out: &out, pending: make(chan chan bool), closed: make(chan struct{})}
	go func() { (<-c.pending) <- true }()
	if !c.askHardware("board revision 91. RISK OF BRICKING. [y/n]: ") {
		t.Fatal("ожидалось подтверждение")
	}
	if !strings.Contains(out.String(), "RISK OF BRICKING") {
		t.Fatalf("вопрос не напечатан: %q", out.String())
	}
	// Отказ.
	c2 := &console{out: io.Discard, pending: make(chan chan bool), closed: make(chan struct{})}
	go func() { (<-c2.pending) <- false }()
	if c2.askHardware("[y/n]: ") {
		t.Fatal("ожидался отказ")
	}
	// Консоль уже остановлена — вопрос получает «нет».
	c3 := &console{out: io.Discard, pending: make(chan chan bool), closed: make(chan struct{})}
	close(c3.closed)
	if c3.askHardware("[y/n]: ") {
		t.Fatal("ожидался отказ после остановки консоли")
	}
	// Консоль останавливается, пока вопрос ждёт ответа.
	c4 := &console{out: io.Discard, pending: make(chan chan bool), closed: make(chan struct{})}
	go func() { time.Sleep(30 * time.Millisecond); close(c4.closed) }()
	if c4.askHardware("[y/n]: ") {
		t.Fatal("ожидался отказ при закрытии консоли")
	}
}

func TestConsoleRoutesHardwareAnswer(t *testing.T) {
	c := &console{pending: make(chan chan bool, 1), closed: make(chan struct{})}
	reply := make(chan bool)
	c.pending <- reply // буферизованный канал: отправка не ждёт получателя
	// Строка «y» должна стать ответом на вопрос, а не командой консоли.
	go c.run(strings.NewReader("y\n"), io.Discard, func() { t.Error("quit не вызывался") })
	select {
	case ok := <-reply:
		if !ok {
			t.Fatal("ожидалось true для y")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ответ не доставлен подтверждению")
	}
}

func TestHardwareMismatchEndToEnd(t *testing.T) {
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return 92079 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	questions := make(chan string, 4)
	b.hook.ask = func(q string) bool { questions <- q; return true }
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01"
	c := dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	// Рамка сообщает ревизию 91, а проверена 92.
	msg := `{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":91,"Software":95000}`
	body := "\x00\x01t\x00\x02" + msg
	exchange(t, c, string([]byte{0x32, byte(len(body))})+body, "\x40\x02\x00\x02")
	exchange(t, c, subscribePacket(1, "DivoomAppBin", "divoom/2/42/get"), "")
	if payload := expectOffer(t, c, 1, 0, 0); payload == nil {
		t.Fatal("подтверждённое предложение не пришло")
	}
	select {
	case q := <-questions:
		if !strings.Contains(q, "91") || !strings.Contains(q, "RISK OF BRICKING") {
			t.Fatalf("вопрос не предупреждает о риске: %q", q)
		}
	default:
		t.Fatal("вопрос оператору не задан")
	}
}

func TestHardwareMismatchRefused(t *testing.T) {
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return 92079 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.1"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	asked := make(chan string, 4)
	b.hook.ask = func(q string) bool { asked <- q; return false }
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	const connect = "\x10\x13\x00\x04MQTT\x04\xc2\x00\x1e\x00\x01d\x00\x01u\x00\x01"
	c := dial()
	exchange(t, c, connect+"p", "\x20\x02\x00\x00")
	msg := `{"Command":"Device/Connect","DeviceType":"Divoom","Hardware":91,"Software":95000}`
	body := "\x00\x01t\x00\x02" + msg
	exchange(t, c, string([]byte{0x32, byte(len(body))})+body, "\x40\x02\x00\x02")
	// Оператор отказал: SUBACK приходит, но предложения нет.
	exchange(t, c, subscribePacket(1, "DivoomAppBin", "divoom/2/42/get"), subackPacket(1, 0, 0))
	st := b.hook.snapshot()
	if st.offers != 0 || st.offerErrors != 0 {
		t.Fatalf("%+v", st)
	}
	select {
	case <-asked:
	default:
		t.Fatal("вопрос оператору не задан")
	}
}

func TestRequestIDs(t *testing.T) {
	pk := packets.Packet{TopicName: "divoom/2/92078/set", Payload: []byte(`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"Divoom","DeviceId":42,"PacketFlag":9}`)}
	id, flag := requestIDs(pk)
	if string(id) != "42" || string(flag) != "9" {
		t.Fatalf("%q %q", id, flag)
	}
	// Без числового DeviceId в JSON номер берётся из темы запроса.
	pk.TopicName = "divoom/2/777/set"
	pk.Payload = []byte(`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"Divoom"}`)
	if id, _ = requestIDs(pk); string(id) != "777" {
		t.Fatalf("%q", id)
	}
	pk.TopicName = "test/state"
	pk.Payload = []byte(`{"DeviceId":"oops"}`)
	if id, flag := requestIDs(pk); id != nil || flag != nil {
		t.Fatalf("%q %q", id, flag)
	}
}

func TestConsole(t *testing.T) {
	rel, err := newRelease(&image{data: []byte("image"), sha256: "sha"}, func() int64 { return 123 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	c := &console{device: netip.MustParseAddr("10.1.1.2"), restrict: true, mqtt: &deviceHook{}, rel: rel}
	req := func(peer, method, path string, expected int) {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = peer + ":4242"
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != expected {
			t.Errorf("%s %s: %d", method, path, w.Code)
		}
	}
	var out bytes.Buffer
	exited := false
	run := func(commands string) { c.run(strings.NewReader(commands), &out, func() { exited = true }) }
	run("last-check")
	if !strings.Contains(out.String(), "No version-check requests yet.") {
		t.Fatal(out.String())
	}
	h := c.mqtt
	h.OnSessionEstablished(nil, packets.Packet{ProtocolVersion: 4})
	h.OnPublish(nil, packets.Packet{Payload: []byte(`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"Divoom"}`)})
	req("10.1.1.3", "GET", rel.filePath, 403)
	req("127.0.0.1", "GET", rel.filePath, 200)
	req("10.1.1.2", "HEAD", rel.filePath, 200)
	req("10.1.1.2", "GET", defaultManifest, 200)
	run("pause")
	req("10.1.1.2", "GET", rel.filePath, 503)
	run("resume")
	req("10.1.1.2", "GET", rel.filePath, 200)
	run("last-check")
	if !strings.Contains(out.String(), "MQTT acknowledgement not required") || !strings.Contains(out.String(), "manifests 1, files 1") {
		t.Fatal(out.String())
	}
	out.Reset()
	run("status\nrelease\nquit\n")
	if !exited || !strings.Contains(out.String(), "manifests 1, files 1") || !strings.Contains(out.String(), `"Version":123`) {
		t.Fatal(out.String())
	}
}

func TestMQTTRejectAnotherAddress(t *testing.T) {
	var reported atomic.Int64
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0", device: "127.0.0.2"}, nil, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	c, err := net.DialTimeout("tcp4", b.address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = c.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("unexpected data")
	}
	if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("unexpected source was left connected")
	}
}

func TestBrokerWithoutDeviceAcceptsAnyPeer(t *testing.T) {
	// Без --device-ip брокер не фильтрует по IP: рамка приходит со своим
	// адресом, который сервер заранее не знает. Соединение с адреса,
	// отличного от адреса прослушивания, должно получить CONNACK 0.
	var reported atomic.Int64
	rel, err := newRelease(&image{data: []byte("image"), sha256: strings.Repeat("ab", 32), sha1: strings.Repeat("cd", 20)}, func() int64 { return 92079 }, "http://127.0.0.1", defaultManifest)
	if err != nil {
		t.Fatal(err)
	}
	b, err := startBroker(context.Background(), brokerConfig{address: "127.0.0.1:0"}, rel, &reported)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	// Весь 127.0.0.0/8 доступен на loopback, поэтому 127.0.0.2 годится в
	// качестве источника, отличного от 127.0.0.1.
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2)}, Timeout: 2 * time.Second}
	c, err := dialer.Dial("tcp4", b.address)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	// CONNECT: чистый вариант без имени и пароля (только client id).
	const connect = "\x10\x0e\x00\x04MQTT\x04\x02\x00\x1e\x00\x02ab"
	exchange(t, c, connect, "\x20\x02\x00\x00")
}

func TestOfflineCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "example.bin")
	if err := os.WriteFile(path, fixture("pixoo64"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--check", "--firmware", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Ошибки конфигурации обнаруживаются до занятия портов 80 и 1883.
	for _, args := range [][]string{
		{"--firmware", path, "--host-ip", "invalid"},
		{"--firmware", path, "--host-ip", "1.2.3.4"},
		{"--firmware", path, "--host-ip", "127.0.0.1", "--path", initPath},
		{"--firmware", path, "--host-ip", "127.0.0.1", "--device-ip", "8.8.8.8"},
	} {
		if err := run(args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCheckIsolation(t *testing.T) {
	h := &deviceHook{}
	connect := func() { h.OnSessionEstablished(nil, packets.Packet{ProtocolVersion: 4}) }
	check := func() {
		h.OnPublish(nil, packets.Packet{FixedHeader: packets.FixedHeader{Qos: 2}, PacketID: 3, Payload: []byte(`{"Command":"FileV2/GetUpdateFileV3","DeviceType":"Divoom"}`)})
	}
	sent := func(kind byte, id uint16) {
		h.OnPacketSent(nil, packets.Packet{FixedHeader: packets.FixedHeader{Type: kind}, PacketID: id}, nil)
	}
	connect()
	check()
	sent(packets.Pubrec, 4)
	sent(packets.Puback, 3)
	if h.snapshot().last.ack != "" {
		t.Fatal("unrelated acknowledgement")
	}
	sent(packets.Pubrec, 3)
	if h.snapshot().last.ack != "PUBREC" {
		t.Fatal("missing PUBREC")
	}
	sent(packets.Pubcomp, 3)
	sent(packets.Publish, 0)
	h.recordGET(1, false)
	if got := h.snapshot().last; got.ack != "PUBCOMP" || got.sent != 1 || got.files != 1 {
		t.Fatalf("%+v", got)
	}
	check()
	h.recordGET(1, true)
	h.OnDisconnect(nil, nil, true)
	connect()
	sent(packets.Pubrec, 3)
	sent(packets.Publish, 0)
	if got := h.snapshot().last; got.ack != "" || got.sent != 0 || got.files != 0 || got.manifests != 0 {
		t.Fatalf("cross-session events %+v", got)
	}
}

func TestConsoleHTTPOnly(t *testing.T) {
	rel, err := newRelease(&image{data: []byte("sample"), sha256: "sample"}, func() int64 { return 1 }, "http://192.168.1.25:8080", "/ota.json")
	if err != nil {
		t.Fatal(err)
	}
	c := &console{device: netip.MustParseAddr("192.168.1.60"), restrict: true, rel: rel}
	request := func(ip, path string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = ip + ":12345"
		w := httptest.NewRecorder()
		c.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", ip, path, w.Code, want)
		}
	}
	var out bytes.Buffer
	run := func(cmd string) { c.run(strings.NewReader(cmd), &out, func() {}) }
	request("192.168.1.61", rel.manifestPath, 403)
	request("192.168.1.61", rel.filePath, 403)
	request("127.0.0.1", rel.manifestPath, 200)
	request("192.168.1.60", rel.manifestPath, 200)
	run("pause")
	request("192.168.1.60", rel.filePath, 503)
	run("resume")
	request("192.168.1.60", rel.filePath, 200)
	run("last-check\nstatus\nhelp")
	if !strings.Contains(out.String(), "manifests 1, files 1") || strings.Contains(out.String(), "last-check") {
		t.Fatal(out.String())
	}
	// Без --device-ip манифест и файл доступны любому узлу, который может
	// достучаться до компьютера (рамку не обязательно знать заранее).
	open := &console{device: netip.MustParseAddr("192.168.1.60"), rel: rel}
	for _, path := range []string{rel.manifestPath, rel.filePath} {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = "192.168.1.61:12345"
		w := httptest.NewRecorder()
		open.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("open mode %s: got %d", path, w.Code)
		}
	}
}

func TestDeviceAddress(t *testing.T) {
	host := netip.MustParseAddr("192.168.1.25")
	for _, value := range []string{"", "0.0.0.0", "1.1.1.1", "127.0.0.1", "::1", "not-an-ip"} {
		if _, err := deviceAddress(value, host); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if _, err := deviceAddress("192.168.1.60", host); err != nil {
		t.Fatal(err)
	}
}

func TestStartupMessagesAreSeparateFromChecks(t *testing.T) {
	h := &deviceHook{}
	for _, body := range []string{
		`{"Command":"Device/Connect","Hardware":92,"Software":92078,"DeviceType":"Divoom"}`,
		`{"Command":"Sys/GetConf","DeviceType":"Divoom"}`,
		`{"Command":"Sys/GetConf","DeviceType":"Different"}`,
		`{"Command":"Sys/GetConf","DeviceType":"Divoom"} trailing`,
	} {
		got, err := h.OnPublish(nil, packets.Packet{Payload: []byte(body)})
		if err != nil || !got.Ignore {
			t.Fatal("unexpected message relay")
		}
	}
	s := h.snapshot()
	if s.settingsRequests != 1 || s.connectRequests != 1 || s.publications != 4 || s.checks != 0 || !s.lastCheck.IsZero() {
		t.Fatal(s)
	}
	var out bytes.Buffer
	c := &console{device: netip.MustParseAddr("127.0.0.1"), mqtt: h}
	c.run(strings.NewReader("status\n"), &out, func() {})
	if !strings.Contains(out.String(), "Device/Connect 1, Sys/GetConf 1") {
		t.Fatal(out.String())
	}
}
