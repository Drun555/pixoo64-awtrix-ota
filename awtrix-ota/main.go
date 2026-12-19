package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"
)

const defaultManifest = "/divoom_update_info.json"

// Фиксированные порты: рамка из ota_1 сама назначает порт 1883 для MQTT
// (строки 8883 в образе нет), а загрузка идёт по HTTP (80) или HTTPS (443).
const (
	httpPort = 80
	mqttPort = 1883
)

// otaVersionThreshold — порог версии из ota_1 (0x401381b5: знаковое
// version > 92078). Предложения с меньшей версией рамка отклоняет.
const otaVersionThreshold = 92078

// минимальная версия, которая проходит проверку рамки.
const minReleaseVersion = otaVersionThreshold + 1

type manifest struct {
	Version int64
	FileID  string `json:"FileId"`
	SHA1    string `json:"Sha1"`
}

type release struct {
	httpsBlock             int
	firmware               *image
	version                func() int64
	origin                 string
	manifestPath, filePath string
}

var validPath = regexp.MustCompile(`^/[a-zA-Z0-9._/-]+$`)

func newRelease(img *image, version func() int64, origin, manifestPath string) (*release, error) {
	if version == nil {
		return nil, errors.New("internal error: no version source")
	}
	if !validPath.MatchString(manifestPath) || path.Clean(manifestPath) != manifestPath || len(origin+manifestPath) > 255 {
		return nil, fmt.Errorf("invalid --path: a short absolute path without query parameters is required")
	}
	// Content-addressed path prevents serving a newer file for a stale manifest.
	filePath := "/fw/" + img.sha256 + ".bin"
	if manifestPath == filePath || len(origin+filePath) > 127 {
		return nil, fmt.Errorf("path conflict or the file URL is too long")
	}
	return &release{firmware: img, version: version, origin: origin, manifestPath: manifestPath, filePath: filePath, httpsBlock: defaultHTTPSBlock}, nil
}

// manifestJSON собирается при каждом запросе: версия может вырасти, когда
// рамка сообщит о своей текущей версии по MQTT.
func (s *release) manifestJSON() ([]byte, error) {
	return json.Marshal(manifest{s.version(), s.origin + s.filePath, s.firmware.sha1})
}

func (s *release) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r)
}

// serve reports a complete response write, not receipt or installation by the client.
func (s *release) serve(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", 405)
		return false
	}
	var payload []byte
	var err error
	switch r.URL.Path {
	case s.manifestPath:
		w.Header().Set("Content-Type", "application/json")
		payload, err = s.manifestJSON()
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return false
		}
	case s.filePath:
		w.Header().Set("Content-Type", "application/octet-stream")
		payload = s.firmware.data
	default:
		http.NotFound(w, r)
		return false
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	n := 0
	if r.Method == "GET" {
		if r.URL.Path == s.filePath && r.TLS != nil {
			return writeFirmwareHTTPS(w, payload, s.httpsBlock)
		}
		n, err = w.Write(payload)
	}
	if err != nil {
		log.Printf("%s %s %s: %d/%d bytes, %v", r.RemoteAddr, r.Method, r.URL.Path, n, len(payload), err)
		return false
	}
	log.Printf("%s %s %s 200 (%d bytes)", r.RemoteAddr, r.Method, r.URL.Path, n)
	return r.Method == http.MethodHead || n == len(payload)
}

// versionFrom — номер предложения обновления: минимум, проходящий проверку
// рамки, плюс один к версии, о которой сообщила рамка (поле Software в
// Device/Connect и Device/ConnectApp). Учёт только максимального: повторные
// сообщения не уменьшают номер.
func versionFrom(reported *atomic.Int64) func() int64 {
	return func() int64 {
		if v := reported.Load() + 1; v > minReleaseVersion {
			return v
		}
		return minReleaseVersion
	}
}

// hostAddress проверяет адрес компьютера: конкретный IPv4 локальной сети или
// loopback. Порт фиксируется (80 для HTTP), поэтому принимается только адрес.
func hostAddress(value string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(value)
	if err != nil || !localIPv4(ip) {
		return netip.Addr{}, errors.New("--host-ip requires a specific local IPv4 address of this computer, for example 192.168.1.25")
	}
	return ip, nil
}

func deviceAddress(value string, listener netip.Addr) (netip.Addr, error) {
	ip, err := netip.ParseAddr(value)
	if err != nil || !localIPv4(ip) {
		return netip.Addr{}, errors.New("specify --device-ip with the local IPv4 address of the device")
	}
	if listener.IsLoopback() != ip.IsLoopback() {
		return netip.Addr{}, errors.New("for Pixoo access, specify the local IPv4 addresses of the computer and the device instead of loopback")
	}
	return ip, nil
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("awtrix-ota", flag.ContinueOnError)
	flags.SetOutput(out)
	firmware := flags.String("firmware", "", "path to the AWTRIX NG firmware file for Pixoo 64 (.bin)")
	hostIP := flags.String("host-ip", "", "local IPv4 of this computer: HTTP 80, HTTPS 443 (self-signed) and MQTT 1883; the address goes into the Device/InitV2 reply")
	mp := flags.String("path", defaultManifest, "HTTP path of the manifest")
	deviceIP := flags.String("device-ip", "", "restrict HTTP, HTTPS and MQTT to a single device IPv4 address")
	httpsBlock := flags.Int("https-block", defaultHTTPSBlock, "HTTPS firmware write size in bytes (1024 to 16384, 0 for original buffering)")
	tlsAuto := flags.Bool("tls-auto", false, "use Go TLS defaults without the TLS 1.2 AES-128-GCM preference")
	initOnly := flags.Bool("init-only", false, "diagnose initialization without sending update offers or serving files")
	check := flags.Bool("check", false, "verify the firmware file only, no network access")
	flags.Usage = func() {
		fmt.Fprintln(out, "awtrix-ota --firmware FILE --host-ip IPv4 [--device-ip IPv4] [--path /file.json]")
		fmt.Fprintln(out, "awtrix-ota --firmware FILE --check")
		fmt.Fprintln(out, "awtrix-ota --init-only --host-ip IPv4 [--device-ip IPv4]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *httpsBlock != 0 && (*httpsBlock < 1024 || *httpsBlock > 16384) {
		return errors.New("--https-block must be 0 or between 1024 and 16384 bytes")
	}
	if flags.NArg() != 0 || ((*check || !*initOnly) && *firmware == "") {
		flags.Usage()
		return fmt.Errorf("specify --firmware FILE or use --init-only")
	}
	var img *image
	var err error
	if !*initOnly || *check {
		img, err = readImage(*firmware)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "AWTRIX NG · Pixoo 64 · %d bytes\nSHA-256  %s\n", len(img.data), img.sha256)
		if *check {
			return nil
		}
	} else {
		fmt.Fprintln(out, "Initialization only: no update offers or file downloads.")
	}
	if *hostIP == "" {
		flags.Usage()
		return fmt.Errorf("the --host-ip IPv4 parameter is required (or use --check)")
	}
	host, err := hostAddress(*hostIP)
	if err != nil {
		return err
	}
	// Версия предложения: минимум, проходящий проверку рамки, плюс один; если
	// рамка сообщит свою версию по MQTT (Device/Connect, Device/ConnectApp),
	// предложение получит номер больше её версии.
	var reportedVersion atomic.Int64
	version := versionFrom(&reportedVersion)
	var device netip.Addr
	if *deviceIP != "" {
		if device, err = deviceAddress(*deviceIP, host); err != nil {
			return err
		}
	}
	httpAddress := net.JoinHostPort(host.String(), strconv.Itoa(httpPort))
	mqttAddress := net.JoinHostPort(host.String(), strconv.Itoa(mqttPort))
	if *mp == initPath {
		return fmt.Errorf("the path %s is already used for MQTT initialization", initPath)
	}
	var rel *release
	var manifestBody []byte
	if !*initOnly {
		rel, err = newRelease(img, version, "http://"+host.String(), *mp)
		if err != nil {
			return err
		}
		rel.httpsBlock = *httpsBlock
		manifestBody, err = rel.manifestJSON()
		if err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// Брокер включён всегда вместе с --host-ip. Аутентификации нет: рамка
	// приходит со своим MAC и DeviceToken, любые креды принимаются.
	dev := ""
	if *deviceIP != "" {
		dev = device.String()
	}
	// Консоль создаётся до брокера: её канал подтверждения ревизии платы
	// (pending/closed) подключается к хуку сразу после старта брокера и до
	// первого соединения рамки, поэтому вопрос не потеряется.
	cli := &console{device: device, restrict: *deviceIP != "", rel: rel, discovery: &discovery{addr: host}, out: out, pending: make(chan chan bool, 1), closed: make(chan struct{})}
	cli.tls.auto = *tlsAuto
	web, err := openWeb(cli, host, httpPort, httpsPort)
	if err != nil {
		return err
	}
	defer web.close()
	b, err := startBroker(ctx, brokerConfig{address: mqttAddress, device: dev}, rel, &reportedVersion)
	if err != nil {
		return err
	}
	defer b.close()
	cli.mqtt = b.hook
	b.hook.ask = cli.askHardware
	done := web.serve()
	log.Printf("HTTPS firmware block=%d, tls-auto=%t", *httpsBlock, *tlsAuto)
	fmt.Fprintf(out, "HTTP   %s | HTTPS %s (self-signed) | awtrix-ota %s\nPress Ctrl+C to stop\n", httpAddress, web.httpsLn.Addr(), buildVersion)
	if rel != nil {
		fmt.Fprintf(out, "Manifest  http://%s%s\n%s\n", host, *mp, manifestBody)
	}
	fmt.Fprintf(out, "MQTT TCP %s | Pixoo %s\n%s\n", mqttAddress, deviceOrAll(device, *deviceIP), cli.commands())
	if host.IsLoopback() {
		fmt.Fprintln(out, "HTTP is reachable only on this computer. For Pixoo access, specify --host-ip with the local network interface address.")
	}
	go cli.run(os.Stdin, out, stop)
	go checkUpdateDomain(ctx, os.Stderr, host, resolveUpdateDomain)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop()
		log.Print("Finishing active transfers. Press Ctrl+C again to interrupt them.")
		drain, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return web.shutdown(drain)
	}
}

func deviceOrAll(device netip.Addr, flag string) string {
	if flag == "" {
		return "any IPv4 (specify --device-ip to restrict)"
	}
	return device.String()
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
