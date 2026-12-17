package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// buildTestAnswer собирает ответ DNS: тот же вопрос и готовые записи.
func buildTestAnswer(t *testing.T, id uint16, domain string, flags uint16, rrs [][]byte) []byte {
	t.Helper()
	question, err := appendDNSName(nil, domain)
	if err != nil {
		t.Fatal(err)
	}
	question = append(question, 0x00, 0x01, 0x00, 0x01)
	msg := make([]byte, 12)
	binary.BigEndian.PutUint16(msg[0:], id)
	binary.BigEndian.PutUint16(msg[2:], flags)
	binary.BigEndian.PutUint16(msg[4:], 1) // QDCOUNT
	binary.BigEndian.PutUint16(msg[6:], uint16(len(rrs)))
	msg = append(msg, question...)
	for _, rr := range rrs {
		msg = append(msg, rr...)
	}
	return msg
}

// aRecord — запись A с указателем сжатия на вопрос (смещение 12).
// Раскладка: имя (указатель, 2) | TYPE (2) | CLASS (2) | TTL (4) | RDLENGTH (2) | RDATA (4).
func aRecord(ip netip.Addr) []byte {
	b := ip.As4()
	return []byte{0xC0, 0x0C, 0x00, 0x01, 0x00, 0x01, 0, 0, 0, 0x3C, 0, 4, b[0], b[1], b[2], b[3]}
}

// cnameRecord — запись CNAME, которая должна пропускаться.
func cnameRecord(target string) []byte {
	name, err := appendDNSName(nil, target)
	if err != nil {
		panic(err)
	}
	rr := []byte{0xC0, 0x0C, 0x00, 0x05, 0x00, 0x01, 0, 0, 0, 0x3C}
	l := make([]byte, 2)
	binary.BigEndian.PutUint16(l, uint16(len(name)))
	return append(append(rr, l...), name...)
}

func TestQueryDNSServerUDP(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	pc.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		buf := make([]byte, 512)
		n, peer, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		// Запрос должен содержать метки домена и флаг рекурсии. В wire-формате
		// домен — это метки с длинами, точек в нём нет.
		if !strings.Contains(string(buf[:n]), "divoom") || !strings.Contains(string(buf[:n]), "gz") {
			return
		}
		if binary.BigEndian.Uint16(buf[2:])&0x0100 == 0 {
			return
		}
		id := binary.BigEndian.Uint16(buf[:2])
		// CNAME перед A: разбор обязан пропустить CNAME и взять A.
		resp := buildTestAnswer(t, id, "app.divoom-gz.com", 0x8180, [][]byte{
			cnameRecord("cdn.example.net"),
			aRecord(netip.MustParseAddr("192.168.1.25")),
		})
		pc.WriteTo(resp, peer)
	}()
	ips, err := queryDNSServer(context.Background(), netip.MustParseAddr("127.0.0.1"), uint16(pc.LocalAddr().(*net.UDPAddr).Port), "app.divoom-gz.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0] != netip.MustParseAddr("192.168.1.25") {
		t.Fatalf("unexpected answers: %v", ips)
	}
}

func TestQueryDNSServerTCPAfterTruncation(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	pc.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		buf := make([]byte, 512)
		_, peer, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		id := binary.BigEndian.Uint16(buf[:2])
		// UDP-ответ с флагом усечения: клиент обязан повторить по TCP.
		resp := buildTestAnswer(t, id, "app.divoom-gz.com", 0x8380, nil)
		pc.WriteTo(resp, peer)
	}()
	// TCP-слушатель занимает тот же номер порта, что и UDP: пространство
	// портов у протоколов разделено, а клиент повторяет усечённый ответ по
	// TCP на тот же адрес и порт.
	tcpPort := pc.LocalAddr().(*net.UDPAddr).Port
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var length [2]byte
		if _, err = io.ReadFull(conn, length[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, err = io.ReadFull(conn, query); err != nil {
			return
		}
		id := binary.BigEndian.Uint16(query[:2])
		resp := buildTestAnswer(t, id, "app.divoom-gz.com", 0x8180, [][]byte{aRecord(netip.MustParseAddr("192.168.1.25"))})
		out := make([]byte, 2+len(resp))
		binary.BigEndian.PutUint16(out, uint16(len(resp)))
		copy(out[2:], resp)
		conn.Write(out)
	}()
	ips, err := queryDNSServer(context.Background(), netip.MustParseAddr("127.0.0.1"), uint16(pc.LocalAddr().(*net.UDPAddr).Port), "app.divoom-gz.com")
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0] != netip.MustParseAddr("192.168.1.25") {
		t.Fatalf("unexpected answers: %v", ips)
	}
}

func TestParseDNSErrors(t *testing.T) {
	id := uint16(0x1234)
	if _, _, err := parseDNSAnswers(make([]byte, 4), id); err == nil {
		t.Error("короткий ответ принят")
	}
	good := buildTestAnswer(t, id, "app.divoom-gz.com", 0x8180, [][]byte{aRecord(netip.MustParseAddr("10.0.0.1"))})
	bad := append([]byte(nil), good...)
	bad[0] = 0xFF // чужой идентификатор (байты 0–1)
	if _, _, err := parseDNSAnswers(bad, id); err == nil {
		t.Error("чужой идентификатор принят")
	}
	if _, _, err := parseDNSAnswers(buildTestAnswer(t, id, "app.divoom-gz.com", 0x8183, nil), id); err == nil || !strings.Contains(err.Error(), "3") {
		t.Errorf("код NXDOMAIN не распознан: %v", err)
	}
}

func TestSkipDNSName(t *testing.T) {
	// "abc" в нулевом смещении (терминатор на индексе 4), затем указатель.
	buf := []byte{3, 'a', 'b', 'c', 0, 0xC0, 0x00}
	if pos, err := skipDNSName(buf, 0); err != nil || pos != 5 {
		t.Fatalf("обычное имя: pos=%d err=%v", pos, err)
	}
	if pos, err := skipDNSName(buf, 5); err != nil || pos != 7 {
		// Имя в смещении 5 — двухбайтовый указатель; имя заканчивается за ним.
		t.Fatalf("указатель: pos=%d err=%v", pos, err)
	}
	if _, err := skipDNSName([]byte{0xC0}, 0); err == nil {
		t.Error("обрыв указателя принят")
	}
	if _, err := skipDNSName([]byte{0xC0, 0xFF}, 0); err == nil {
		t.Error("указатель вне пакета принят")
	}
	// Указатель на самое себя валиден: имя заканчивается на указателе.
	if pos, err := skipDNSName([]byte{0xC0, 0x00}, 0); err != nil || pos != 2 {
		t.Errorf("указатель на себя: pos=%d err=%v", pos, err)
	}
	if _, err := skipDNSName([]byte{3, 'a'}, 0); err == nil {
		t.Error("обрыв метки принят")
	}
}

func TestBuildDNSQuery(t *testing.T) {
	q, err := buildDNSQuery(0x1234, "App.Divoom-gz.com.")
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		3, 'a', 'p', 'p', 9, 'd', 'i', 'v', 'o', 'o', 'm', '-', 'g', 'z', 3, 'c', 'o', 'm', 0,
		0x00, 0x01, 0x00, 0x01,
	}
	if string(q) != string(want) {
		t.Fatalf("query mismatch:\n got %v\nwant %v", q, want)
	}
	for _, bad := range []string{"", "a..com", strings.Repeat("a", 64) + ".com"} {
		if _, err := buildDNSQuery(1, bad); err == nil {
			t.Errorf("принят некорректный домен %q", bad)
		}
	}
}

func TestDNSServersFromConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	data := "# комментарий\nnameserver 10.0.0.1\nnameserver 10.0.0.1\nnameserver не-адрес\nsearch example.test\nnameserver 10.0.0.2\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	servers, err := dnsServersFromConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 2 || servers[0] != netip.MustParseAddr("10.0.0.1") || servers[1] != netip.MustParseAddr("10.0.0.2") {
		t.Fatalf("unexpected servers: %v", servers)
	}
	empty := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(empty, []byte("# пусто\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := dnsServersFromConfig(empty); err == nil || !strings.Contains(err.Error(), "nameserver") {
		t.Errorf("пустой конфиг не отклонён: %v", err)
	}
	if _, err := dnsServersFromConfig(filepath.Join(t.TempDir(), "нет")); err == nil {
		t.Error("отсутствующий конфиг принят")
	}
}

func TestCheckUpdateDomain(t *testing.T) {
	stub := func(ips []netip.Addr, err error) func(context.Context, string) ([]netip.Addr, error) {
		return func(context.Context, string) ([]netip.Addr, error) { return ips, err }
	}
	host := netip.MustParseAddr("192.168.1.25")
	var buf strings.Builder
	// Домен разрешается в адрес --host-ip: молчим.
	checkUpdateDomain(context.Background(), &buf, host, stub([]netip.Addr{
		netip.MustParseAddr("93.184.216.34"), host,
	}, nil))
	if buf.Len() != 0 {
		t.Errorf("лишнее предупреждение: %q", buf.String())
	}
	// Другой адрес: предупреждение с ожидаемым и полученным адресом.
	buf.Reset()
	checkUpdateDomain(context.Background(), &buf, host, stub([]netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil))
	if s := buf.String(); !strings.Contains(s, "WARNING") || !strings.Contains(s, "93.184.216.34") || !strings.Contains(s, "192.168.1.25") {
		t.Errorf("предупреждение неполное: %q", s)
	}
	// Ошибка запроса: предупреждение с текстом ошибки.
	buf.Reset()
	checkUpdateDomain(context.Background(), &buf, host, stub(nil, errors.New("время ожидания")))
	if s := buf.String(); !strings.Contains(s, "WARNING") || !strings.Contains(s, "время ожидания") {
		t.Errorf("предупреждение неполное: %q", s)
	}
	// Пустой ответ без ошибок тоже не совпадает с адресом компьютера.
	buf.Reset()
	checkUpdateDomain(context.Background(), &buf, host, stub(nil, nil))
	if !strings.Contains(buf.String(), "WARNING") {
		t.Errorf("пустой ответ не вызвал предупреждения: %q", buf.String())
	}
	// Отменённый контекст: предупреждение не печатаем.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	buf.Reset()
	checkUpdateDomain(ctx, &buf, host, stub(nil, errors.New("отмена")))
	if buf.Len() != 0 {
		t.Errorf("предупреждение при отмене: %q", buf.String())
	}
}
