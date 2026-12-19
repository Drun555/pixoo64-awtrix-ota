package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

type console struct {
	tls              tlsStats
	device           netip.Addr
	restrict         bool // --device-ip задан: файлы и инициализация только с этого адреса
	mqtt             *deviceHook
	discovery        *discovery
	rel              *release
	out              io.Writer      // вывод вопросов оператору (askHardware)
	pending          chan chan bool // ожидающий подтверждением ревизии платы ответ
	closed           chan struct{}  // консоль остановлена: ждущий вопрос получает «нет»
	paused           atomic.Bool
	manifests, files atomic.Uint64
}

// askHardware печатает вопрос в консоль и ждёт ответа оператора (y/n) со
// строки ввода. Возвращает false, если консоль уже остановлена или ответ не
// утвердительный. Вызывается из потока брокера, пока обрабатывается запрос
// рамки, поэтому жёсткого ожидания нет: закрытый stdin или quit снимают вопрос.
func (c *console) askHardware(question string) bool {
	if c.pending == nil || c.closed == nil || c.out == nil {
		return false
	}
	select {
	case <-c.closed:
		return false
	default:
	}
	fmt.Fprintln(c.out, question)
	reply := make(chan bool)
	select {
	case c.pending <- reply:
		select {
		case ok := <-reply:
			return ok
		case <-c.closed:
			return false
		}
	case <-c.closed:
		return false
	}
}

func (c *console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS != nil {
		w = c.logHTTPS(w, r)
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	device := err == nil && peer.Addr().Unmap() == c.device
	switch {
	case c.restrict && !device && (err != nil || !peer.Addr().IsLoopback()):
		http.Error(w, "Forbidden", http.StatusForbidden)
	case c.restrict && c.discovery != nil && r.URL.Path == initPath && !device:
		http.Error(w, "Forbidden", http.StatusForbidden)
	case c.paused.Load():
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Paused", http.StatusServiceUnavailable)
	case c.discovery != nil && r.URL.Path == initPath:
		if c.discovery.serve(w, r, time.Now()) && r.TLS != nil {
			c.tls.initOK.Add(1)
			log.Print("HTTPS Device/InitV2 reply sent")
		}
	case c.rel == nil:
		http.NotFound(w, r)
	default:
		// Associate a completed write with the check seen when the GET began.
		var check uint64
		if c.mqtt != nil {
			check = c.mqtt.snapshot().checks
		}
		if c.rel.serve(w, r) && (device || !c.restrict) && r.Method == http.MethodGet {
			if c.mqtt != nil {
				c.mqtt.recordGET(check, r.URL.Path == c.rel.manifestPath)
			}
			if r.URL.Path == c.rel.manifestPath {
				c.manifests.Add(1)
			} else {
				c.files.Add(1)
			}
		}
	}
}

func (c *console) pixoo() string {
	if c.restrict {
		return c.device.String()
	}
	return "any IPv4"
}

func (c *console) commands() string {
	if c.mqtt == nil {
		return "Commands: status, release, pause, resume, help, quit"
	}
	return "Commands: status, last-check, release, pause, resume, help, quit"
}

func (s mqttStats) describeCheck() string {
	if s.checks == 0 {
		return "No version-check requests yet."
	}
	last := s.last
	ack := last.ack
	if last.qos == 0 {
		ack = "not required"
	} else if ack == "" {
		ack = "not recorded"
	}
	return fmt.Sprintf("Check #%d at %s | session %d, MQTT level %d, QoS %d | MQTT acknowledgement %s | outgoing PUBLISH in this session after the request %d | update offers %d, errors %d, subscribers at send time %d | HTTP GET after the request from the device IP: manifests %d, files %d",
		s.checks, s.lastCheck.Format(time.RFC3339), last.session, last.protocol, last.qos, ack, last.sent, s.offers, s.offerErrors, s.offerSubs, last.manifests, last.files)
}

func (c *console) run(in io.Reader, out io.Writer, quit func()) {
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		// Если висит подтверждение ревизии платы, эта строка — его ответ,
		// а не команда консоли.
		select {
		case reply := <-c.pending:
			answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
			reply <- answer == "y" || answer == "yes"
			continue
		default:
		}
		switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
		case "status":
			serving := "active"
			if c.paused.Load() {
				serving = "paused"
			}
			if c.mqtt == nil {
				fmt.Fprintf(out, "Pixoo %s | HTTP %s, manifests %d, files %d%s\n", c.pixoo(), serving, c.manifests.Load(), c.files.Load(), c.discovery.status()+c.tls.status())
				continue
			}
			st := c.mqtt.snapshot()
			state, last := "offline", "-"
			if st.online {
				state = "online"
			}
			if !st.lastCheck.IsZero() {
				last = st.lastCheck.Format(time.RFC3339)
			}
			fmt.Fprintf(out, "Pixoo %s %s | MQTT sessions %d, subscriptions %d, publications %d, version checks %d, last %s, update offers %d | Device/Connect %d, Sys/GetConf %d | HTTP %s, manifests %d, files %d%s\n",
				c.pixoo(), state, st.sessions, st.subscriptions, st.publications, st.checks, last, st.offers, st.connectRequests, st.settingsRequests, serving, c.manifests.Load(), c.files.Load(), c.discovery.status()+c.tls.status())
		case "last-check":
			if c.mqtt == nil {
				fmt.Fprintln(out, "MQTT is off. Use status for HTTP statistics.")
				continue
			}
			fmt.Fprintln(out, c.mqtt.snapshot().describeCheck())
		case "release":
			if c.rel == nil {
				fmt.Fprintln(out, "Initialization only: no release loaded.")
				continue
			}
			body, err := c.rel.manifestJSON()
			if err != nil {
				fmt.Fprintln(out, "Failed to build the manifest:", err)
				continue
			}
			fmt.Fprintf(out, "%s\nSHA-256  %s\n", body, c.rel.firmware.sha256)
			if v := c.rel.version(); v <= otaVersionThreshold {
				fmt.Fprintf(out, "Pixoo accepts only Version greater than %d; number %d will not work.\n", otaVersionThreshold, v)
			} else {
				fmt.Fprintf(out, "The version is chosen automatically: at least %d, plus one above the version reported by the device (Device/Connect, Device/ConnectApp).\n", minReleaseVersion)
			}
		case "pause":
			c.paused.Store(true)
			fmt.Fprintln(out, "HTTP paused. Transfers in progress continue.")
		case "resume":
			c.paused.Store(false)
			fmt.Fprintln(out, "HTTP active.")
		case "quit", "exit":
			quit()
			return
		case "":
		default:
			fmt.Fprintln(out, c.commands())
		}
	}
	// Closed stdin is normal for a background process. Ждущий вопрос
	// подтверждения ревизии получает «нет».
	if c.closed != nil {
		close(c.closed)
	}
}
