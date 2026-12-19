package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// updateDomains — домены облака Divoom, которые рамка резолвит при обновлении:
// app.divoom-gz.com — адрес инициализации (Device/InitV2 и MQTT),
// f.divoom-gz.com и fin.divoom-gz.com — базовые адреса скачивания прошивки
// (на реальной Pixoo 64 HW 92 / FW 92078 загрузка идёт с fin.divoom-gz.com).
// Сырые IP 120.76.41.61 и 47.88.33.110 недостижимы: ветка выбора требует
// config[1] (use_ip_flag) != 0, а этот байт обнуляется при каждой загрузке
// и writers в образе нет. После старта сервер проверяет, разрешаются ли
// домены в адрес --host-ip.
var updateDomains = []string{"app.divoom-gz.com", "f.divoom-gz.com", "fin.divoom-gz.com"}

// dnsTimeout — предел на один запрос к одному DNS-серверу.
const dnsTimeout = 2 * time.Second

// localIPv4 — конкретный IPv4 локальной сети или loopback. Тот же признак
// используется для --host-ip и --device-ip.
func localIPv4(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// checkUpdateDomain после старта проверяет, разрешаются ли домена updateDomains
// в адрес компьютера из --host-ip. Если какой-то разрешается не в него (другой
// адрес, ошибка, NXDOMAIN или DNS-серверы не ответили) — печатается крупное
// предупреждение. Сервер продолжает работать. Запрос идёт напрямую к
// DNS-серверам, минуя кэши ОС. lookup внедряется в тестах; в бою это
// resolveUpdateDomain.
func checkUpdateDomain(ctx context.Context, out io.Writer, host netip.Addr, lookup func(context.Context, string) ([]netip.Addr, error)) {
	for _, domain := range updateDomains {
		ips, err := lookup(ctx, domain)
		if ctx.Err() != nil {
			return // программу уже останавливают, предупреждение неактуально
		}
		if err == nil && hasAddr(ips, host) {
			continue // домен разрешается в адрес компьютера, молчим
		}
		fmt.Fprint(out, updateDomainWarning(domain, err, ips, host))
	}
}

func hasAddr(ips []netip.Addr, host netip.Addr) bool {
	for _, ip := range ips {
		if ip == host {
			return true
		}
	}
	return false
}

func updateDomainWarning(domain string, err error, ips []netip.Addr, host netip.Addr) string {
	var b strings.Builder
	b.WriteString("\n==========================================================================\n")
	b.WriteString("WARNING: domain " + domain + " does not resolve to the computer address " + host.String() + ".\n")
	if err != nil {
		fmt.Fprintf(&b, "Failed to resolve domain %s: %v.\n", domain, err)
	} else {
		fmt.Fprintf(&b, "Domain %s resolves to %s, expected %s.\n", domain, joinAddrs(ips), host)
	}
	b.WriteString("During an update the Pixoo frame resolves the divoom-gz.com domains\n")
	b.WriteString("itself and may not find this server. Make sure the network DNS server\n")
	fmt.Fprintf(&b, "resolves domain %s to %s, then restart the program.\n", domain, host)
	b.WriteString("The DNS cache may still hold the old answer: flush it (for example\n")
	b.WriteString("resolvectl flush-caches) or wait for the TTL to expire.\n")
	b.WriteString("==========================================================================\n\n")
	return b.String()
}

func joinAddrs(ips []netip.Addr) string {
	parts := make([]string, 0, len(ips))
	for _, ip := range ips {
		parts = append(parts, ip.String())
	}
	return strings.Join(parts, ", ")
}

// resolveUpdateDomain получает адреса домена прямым DNS-запросом
// к серверам из /etc/resolv.conf. Запрос уходит по протоколу DNS на сервер,
// минуя /etc/hosts, nsswitch и клиентские кэши (nscd, glibc). Кэш самого
// DNS-сервера, указанного в конфигурации (например, локальный stub-резолвер),
// клиент обойти не может.
func resolveUpdateDomain(ctx context.Context, domain string) ([]netip.Addr, error) {
	return resolveUpdateDomainConf(ctx, domain, "/etc/resolv.conf")
}

func resolveUpdateDomainConf(ctx context.Context, domain, configPath string) ([]netip.Addr, error) {
	servers, err := dnsServersFromConfig(configPath)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, server := range servers {
		ips, err := queryDNSServer(ctx, server, dnsPort, domain)
		if err == nil {
			return ips, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no DNS server responded")
	}
	return nil, fmt.Errorf("DNS servers %s did not respond: %w", joinAddrs(servers), lastErr)
}

// dnsPort — стандартный порт DNS.
const dnsPort = 53

// dnsServersFromConfig читает строки nameserver из resolv.conf. Строки
// options, search и комментарии игнорируются; повторы и невалидные адреса
// отбрасываются.
func dnsServersFromConfig(path string) ([]netip.Addr, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var servers []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		if err != nil || seen[ip] {
			continue
		}
		seen[ip] = true
		servers = append(servers, ip)
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("no usable nameserver entries in %s", path)
	}
	return servers, nil
}

// queryDNSServer отправляет запрос типа A на сервер и возвращает IPv4-адреса
// из секции ответов. При флаге усечения ответ повторяется по TCP.
func queryDNSServer(ctx context.Context, server netip.Addr, port uint16, domain string) ([]netip.Addr, error) {
	id := uint16(rand.Uint32())
	query, err := buildDNSQuery(id, domain)
	if err != nil {
		return nil, err
	}
	target := net.JoinHostPort(server.String(), strconv.Itoa(int(port)))
	udp := net.Dialer{}
	conn, err := udp.DialContext(ctx, "udp", target)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(dnsTimeout)); err != nil {
		return nil, err
	}
	if _, err = conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	ips, truncated, err := parseDNSAnswers(buf[:n], id)
	if err != nil {
		return nil, err
	}
	if !truncated {
		return ips, nil
	}
	return queryDNSServerTCP(ctx, server, port, query)
}

func queryDNSServerTCP(ctx context.Context, server netip.Addr, port uint16, query []byte) ([]netip.Addr, error) {
	target := net.JoinHostPort(server.String(), strconv.Itoa(int(port)))
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(dnsTimeout)); err != nil {
		return nil, err
	}
	framed := make([]byte, 2+len(query))
	binary.BigEndian.PutUint16(framed, uint16(len(query)))
	copy(framed[2:], query)
	if _, err = conn.Write(framed); err != nil {
		return nil, err
	}
	var length [2]byte
	if _, err = io.ReadFull(conn, length[:]); err != nil {
		return nil, err
	}
	buf := make([]byte, binary.BigEndian.Uint16(length[:]))
	if _, err = io.ReadFull(conn, buf); err != nil {
		return nil, err
	}
	id := binary.BigEndian.Uint16(query)
	ips, _, err := parseDNSAnswers(buf, id)
	return ips, err
}

// buildDNSQuery собирает запрос типа A с рекурсией.
func buildDNSQuery(id uint16, domain string) ([]byte, error) {
	question, err := appendDNSName(nil, domain)
	if err != nil {
		return nil, err
	}
	question = append(question, 0x00, 0x01, 0x00, 0x01) // QTYPE A, QCLASS IN
	msg := make([]byte, 12, 12+len(question))
	binary.BigEndian.PutUint16(msg[0:], id)
	binary.BigEndian.PutUint16(msg[2:], 0x0100) // recursion desired
	binary.BigEndian.PutUint16(msg[4:], 1)      // QDCOUNT
	msg = append(msg, question...)
	return msg, nil
}

func appendDNSName(dst []byte, domain string) ([]byte, error) {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	if domain == "" || len(domain) > 253 {
		return nil, errors.New("invalid domain name")
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || len(label) > 63 {
			return nil, fmt.Errorf("invalid label in %q", domain)
		}
		dst = append(dst, byte(len(label)))
		dst = append(dst, label...)
	}
	return append(dst, 0), nil
}

// parseDNSAnswers проверяет заголовок и возвращает IPv4-адреса из секции
// ответов. Ответы других типов (CNAME, AAAA и т.п.) пропускаются: рамка
// использует IPv4.
func parseDNSAnswers(msg []byte, id uint16) (ips []netip.Addr, truncated bool, err error) {
	if len(msg) < 12 {
		return nil, false, errors.New("short DNS response")
	}
	if got := binary.BigEndian.Uint16(msg[0:]); got != id {
		return nil, false, fmt.Errorf("response ID %d does not match the query ID %d", got, id)
	}
	flags := binary.BigEndian.Uint16(msg[2:])
	if code := flags & 0x000F; code != 0 {
		return nil, false, fmt.Errorf("DNS response code %d", code)
	}
	truncated = flags&0x0200 != 0
	question := int(binary.BigEndian.Uint16(msg[4:]))
	answers := int(binary.BigEndian.Uint16(msg[6:]))
	pos := 12
	for i := 0; i < question; i++ {
		var err error
		if pos, err = skipDNSName(msg, pos); err != nil {
			return nil, false, err
		}
		pos += 4 // QTYPE и QCLASS
	}
	for i := 0; i < answers; i++ {
		if pos, err = skipDNSName(msg, pos); err != nil {
			return nil, false, err
		}
		if pos+10 > len(msg) {
			return nil, false, errors.New("truncated answer record")
		}
		rtype := binary.BigEndian.Uint16(msg[pos:])
		rclass := binary.BigEndian.Uint16(msg[pos+2:])
		rdLength := int(binary.BigEndian.Uint16(msg[pos+8:]))
		pos += 10
		if pos+rdLength > len(msg) {
			return nil, false, errors.New("truncated record data")
		}
		if rtype == 1 && rclass == 1 && rdLength == 4 {
			ips = append(ips, netip.AddrFrom4([4]byte(msg[pos:pos+4])))
		}
		pos += rdLength
	}
	return ips, truncated, nil
}

// skipDNSName пропускает доменное имя, начиная с pos, и возвращает позицию
// первого байта после имени. Указатель сжатия (0xC0…) завершает имя на себе:
// разбор продолжается сразу за двумя байтами указателя, поэтому цепочка
// указателей не проходит по пакетаю и не может зациклить разбор. Цель
// указателя проверяется на нахождение внутри ответа.
func skipDNSName(msg []byte, pos int) (int, error) {
	for {
		if pos < 0 || pos >= len(msg) {
			return 0, errors.New("domain name outside the DNS response")
		}
		switch l := int(msg[pos]); {
		case l == 0:
			return pos + 1, nil
		case l&0xC0 == 0xC0:
			if pos+2 > len(msg) {
				return 0, errors.New("truncated compression pointer in the DNS response")
			}
			target := int(binary.BigEndian.Uint16(msg[pos:]) & 0x3FFF)
			if target >= len(msg) {
				return 0, errors.New("compression pointer outside the DNS response")
			}
			return pos + 2, nil
		default:
			pos += l + 1
		}
	}
}
