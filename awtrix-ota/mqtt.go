package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"
)

type brokerConfig struct {
	address, device string
}

// validate проверяет адрес прослушивания: конкретный локальный IPv4
// (порт в тестах может быть 0, в бою всегда 1883).
func (cfg brokerConfig) validate() (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(cfg.address)
	if err != nil {
		return netip.Addr{}, errors.New("--host-ip requires a specific local IPv4 address of this computer")
	}
	ip := ap.Addr()
	if !ip.Is4() || !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return netip.Addr{}, errors.New("--host-ip requires a specific local IPv4 address of this computer")
	}
	if cfg.device == "" {
		// Без --device-ip фильтр по IP не применяется: адрес рамки заранее
		// неизвестен, принимается любой узел, который может достучаться до
		// компьютера. Недействительный адрес в принятом сокете означает
		// «фильтра нет».
		return netip.Addr{}, nil
	}
	return deviceAddress(cfg.device, ip)
}

type mqttStats struct {
	online                                        bool
	sessions, subscriptions, publications, checks uint64
	connectRequests, settingsRequests             uint64
	offers, offerErrors                           uint64
	offerSubs                                     int
	lastCheck                                     time.Time
	protocol                                      byte
	last                                          checkActivity
}

// Keep observations only. An HTTP request or an outgoing MQTT publication
// after a check does not establish that the check caused it.
type checkActivity struct {
	session                uint64
	protocol, qos          byte
	packetID               uint16
	ack                    string
	sent, manifests, files uint64
}

// clientSession — что подписался один сеанс клиента. Рамка при подключении
// подписывается (0x4018470c, ota_1 0x40131640…0x4013169f) на DivoomApp,
// DivoomAppBin, divoom/2/<номер>/get и divoom/2/DeviceHeart; номер из темы
// .../get — тот же DeviceId, который рамка ждёт в предложении.
type clientSession struct {
	deviceID          json.RawMessage
	bin, offered      bool
	missingIDReported bool
}

const pubrecBurstDelay = 400 * time.Millisecond

type deviceHook struct {
	mqtt.HookBase
	reported    *atomic.Int64     // версия рамки из Device/Connect и Device/ConnectApp
	hardware    atomic.Int64      // ревизия платы рамки (поле Hardware), 0 — неизвестна
	ask         func(string) bool // опрос оператора о продолжении (nil — спросят нельзя)
	server      *mqtt.Server
	rel         *release
	pubrecDelay time.Duration
	mu          sync.Mutex
	lastPubrec  time.Time
	stats       mqttStats
	clients     map[string]*clientSession
}

func (*deviceHook) ID() string { return "pixoo-console" }

func (*deviceHook) Provides(event byte) bool {
	switch event {
	case mqtt.OnACLCheck, mqtt.OnConnectAuthenticate, mqtt.OnSessionEstablished, mqtt.OnDisconnect, mqtt.OnSubscribed, mqtt.OnPublish, mqtt.OnPacketEncode, mqtt.OnPacketSent:
		return true
	}
	return false
}

// OnPacketEncode pauses once per burst before the first QoS 2 PUBREC so a real
// Pixoo 64 can finish its initial publish burst without dropping the session at
// LAN latency.
func (h *deviceHook) OnPacketEncode(_ *mqtt.Client, pk packets.Packet) packets.Packet {
	if pk.FixedHeader.Type == packets.Pubrec && h.pubrecDelay > 0 {
		h.mu.Lock()
		first := time.Since(h.lastPubrec) > time.Second
		h.lastPubrec = time.Now()
		h.mu.Unlock()
		if first {
			time.Sleep(h.pubrecDelay)
		}
	}
	return pk
}

// Аутентификации нет намеренно: рамка приходит со своим MAC в качестве
// имени и DeviceToken в качестве пароля (значение токена рамка берёт из
// настроек, обычно нули). Брокер принимает любые учётные данные; доступ
// ограничен IP-адресом устройства и локальной сетью.
func (*deviceHook) OnConnectAuthenticate(_ *mqtt.Client, _ packets.Packet) bool {
	return true
}

func (*deviceHook) OnACLCheck(_ *mqtt.Client, topic string, _ bool) bool {
	return !strings.HasPrefix(topic, "$")
}

func (h *deviceHook) snapshot() mqttStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stats
}

func (h *deviceHook) OnSessionEstablished(cl *mqtt.Client, pk packets.Packet) {
	// Accept a retained Will at CONNECT, but never replay device data to
	// the next client if this connection drops.
	if cl != nil {
		atomic.StoreUint32(&cl.Properties.Will.Flag, 0)
	}
	h.mu.Lock()
	h.lastPubrec = time.Time{}
	h.stats.online = true
	h.stats.sessions++
	h.stats.protocol = pk.ProtocolVersion
	h.mu.Unlock()
	log.Printf("MQTT device connected, protocol level %d", pk.ProtocolVersion)
}

func (h *deviceHook) OnDisconnect(cl *mqtt.Client, _ error, _ bool) {
	h.mu.Lock()
	h.stats.online = false
	if cl != nil {
		// Новый сеанс получает свежее состояние и право на новое предложение.
		delete(h.clients, cl.ID)
	}
	h.mu.Unlock()
	log.Print("MQTT device disconnected")
}

func (h *deviceHook) OnSubscribed(cl *mqtt.Client, pk packets.Packet, codes []byte) {
	h.mu.Lock()
	for _, code := range codes {
		if code <= 2 {
			h.stats.subscriptions++
		}
	}
	// Подписка рамки на DivoomAppBin — сигнал отправить предложение сразу,
	// не дожидаясь ночной проверки: настоящее облако так и делает («обновить
	// сейчас»), а временной фильтр 02:00–03:59 на приём команды 0x5c не
	// действует. Номер устройства берём из темы divoom/2/<номер>/get; без него
	// предложение было бы отклонено (DeviceId сверяется в 0x4013eccf).
	var offer json.RawMessage
	warn := false
	if cl != nil && cl.ID != mqtt.InlineClientId {
		st := h.session(cl.ID)
		for i, sub := range pk.Filters {
			if i < len(codes) && codes[i] > 2 {
				continue // подписка отклонена (ACL или ошибка фильтра)
			}
			// Тема предложения одноуровневая, поэтому её покрывают только
			// точное совпадение и одиночные подстановочные знаки.
			if sub.Filter == offerTopic || sub.Filter == "+" || sub.Filter == "#" {
				st.bin = true
			}
			if st.deviceID == nil {
				if m := topicDeviceID.FindStringSubmatch(sub.Filter); m != nil {
					st.deviceID = json.RawMessage(m[1])
				}
			}
		}
		if st.bin && !st.offered {
			if st.deviceID != nil {
				st.offered = true
				offer = st.deviceID
			} else if !st.missingIDReported {
				st.missingIDReported = true
				warn = true
			}
		}
	}
	h.mu.Unlock()
	if warn {
		log.Print("Pixoo subscribed to DivoomAppBin, but the device number is unknown: update offer not sent. A subscription to divoom/2/<number>/get is required.")
	}
	if offer != nil {
		// mochi доставляет подписчикам синхронно, поэтому предложение
		// уходит клиенту раньше SUBACK этого же запроса.
		h.sendUpdateOffer(offer, nil, "Pixoo subscribed to DivoomAppBin")
	}
}

// session возвращает состояние сеанса клиента, создавая его при первом
// вызове. Вызывается под захваченным h.mu.
func (h *deviceHook) session(id string) *clientSession {
	if h.clients == nil {
		h.clients = map[string]*clientSession{}
	}
	st := h.clients[id]
	if st == nil {
		st = &clientSession{}
		h.clients[id] = st
	}
	return st
}

func (h *deviceHook) OnPublish(cl *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	if cl != nil && cl.ID == mqtt.InlineClientId {
		// Это предложение самого брокера, а не запрос устройства.
		return pk, nil
	}
	var msg struct{ Command, DeviceType string }
	known := json.Unmarshal(pk.Payload, &msg) == nil && msg.DeviceType == "Divoom"
	check := known && msg.Command == "FileV2/GetUpdateFileV3"
	var deviceID, packetFlag json.RawMessage
	if check {
		deviceID, packetFlag = requestIDs(pk)
	}
	var pushDeviceID json.RawMessage
	replyTopic := offerTopic
	h.mu.Lock()
	h.stats.publications++
	if known {
		switch msg.Command {
		case "Device/Connect":
			h.stats.connectRequests++
			h.rememberStatus(pk)
			// Real Pixoo 64 (HW 92 / FW 92078) subscribes to divoom/2/<id>/get
			// and divoom/2/DeviceHeart, not DivoomAppBin. Once it reports
			// Device/Connect, push Sys/PushUpdate on its /get topic.
			if cl != nil {
				st := h.session(cl.ID)
				if st.deviceID != nil && !st.bin && !st.offered {
					st.offered = true
					pushDeviceID = st.deviceID
				}
			}
		case "Device/ConnectApp":
			h.rememberStatus(pk)
		case "Sys/GetConf":
			h.stats.settingsRequests++
		}
	}
	if check {
		if cl != nil {
			st := h.session(cl.ID)
			if !st.bin && st.deviceID != nil {
				replyTopic = deviceGetTopic(st.deviceID)
			}
		}
		h.stats.checks++
		h.stats.lastCheck = time.Now()
		h.stats.last = checkActivity{
			session: h.stats.sessions, protocol: h.stats.protocol,
			qos: pk.FixedHeader.Qos, packetID: pk.PacketID,
		}
	} else if pk.PacketID != 0 && h.stats.last.packetID == pk.PacketID {
		// The client can reuse a packet ID on a subsequent publication.
		h.stats.last.packetID = 0
	}
	h.mu.Unlock()
	if check {
		h.sendUpdateOfferTo(replyTopic, deviceID, packetFlag, "Pixoo requested a version check")
	} else if pushDeviceID != nil {
		h.sendPushUpdate(pushDeviceID, "Pixoo sent Device/Connect")
	}
	// Keep MQTT transport acknowledgements, but never retain or relay device data.
	pk.Ignore = true
	return pk, nil
}

// testedHardware — ревизия платы Pixoo 64, на которой проверена прошивка
// AWTRIX. Рамка сообщает её числом в поле Hardware сообщений Device/Connect
// и Device/ConnectApp (сериализация 0x40157eb2 идёт тем же путём, что и
// Software). При другой ревизии предложение обновления требует подтверждения
// оператора: прошивка на непроверенной плате может превратить её в «кирпич».
const testedHardware = 92

// rememberStatus записывает версию прошивки и ревизию платы, о которых
// сообщила рамка (поля Software и Hardware в Device/Connect и
// Device/ConnectApp). Предложение обновления получит номер больше этой
// версии. Учёт версии только максимального: повторные сообщения не уменьшают
// номер. Ревизия платы хранится как есть — она не меняется в процессе работы.
func (h *deviceHook) rememberStatus(pk packets.Packet) {
	var m struct {
		Software int64           `json:"Software"`
		Hardware json.RawMessage `json:"Hardware"`
	}
	if json.Unmarshal(pk.Payload, &m) != nil {
		return
	}
	if hw, ok := parseHardware(m.Hardware); ok {
		h.hardware.Store(hw)
	}
	if h.reported == nil || m.Software <= 0 {
		return
	}
	for {
		old := h.reported.Load()
		if m.Software <= old || h.reported.CompareAndSwap(old, m.Software) {
			return
		}
	}
}

// parseHardware принимает ревизию платы числом или строкой с числом.
func parseHardware(raw json.RawMessage) (int64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	hw, err := strconv.ParseInt(s, 10, 64)
	if err != nil || hw <= 0 {
		return 0, false
	}
	return hw, true
}

// offerTopic — тема, на которую рамка подписывается для команд приложения
// и предложений обновлений (подписки ota_1: 0x40131640…0x4013169f). Приёмный
// разбор (0x4013ebb5) обрабатывает как команду только темы с этой подстрокой.
const offerTopic = "DivoomAppBin"

// topicDeviceID — номер из темы divoom/2/<id>/... (0x40133996 для запроса
// проверки; та же подстановка строит тему подписки divoom/2/<id>/get в
// 0x40131678, откуда берётся номер для предложения после подписки).
var topicDeviceID = regexp.MustCompile(`^divoom/2/([0-9]{1,9})/`)

// updateOffer — ответ на FileV2/GetUpdateFileV3. Парсер 0x40155f18 читает
// Version (int → +0x004), FileId (строка → +0x008) и Sha1 (строка → +0x108).
// UTCTime должно отсутствовать: фильтр времени 0x4013eccf пропускает только
// команды 0 и 0x17. Положительный ReturnCode отвергает пакет (0x40140277).
type updateOffer struct {
	Command    string          `json:"Command"`
	DeviceId   json.RawMessage `json:"DeviceId,omitempty"`
	PacketFlag json.RawMessage `json:"PacketFlag,omitempty"`
	DeviceType string          `json:"DeviceType"`
	Version    int64           `json:"Version"`
	FileId     string          `json:"FileId"`
	Sha1       string          `json:"Sha1"`
}

func buildUpdateOffer(rel *release, deviceID, packetFlag json.RawMessage) ([]byte, error) {
	return json.Marshal(updateOffer{
		Command:    "FileV2/GetUpdateFileV3",
		DeviceId:   deviceID,
		PacketFlag: packetFlag,
		DeviceType: "Divoom",
		Version:    rel.version(),
		// Задача скачивания (флаг 1, 0x4013784c → 0x4011b01b) склеивает
		// зашитый базовый адрес с FileId, поэтому путь должен быть относительным.
		FileId: strings.TrimPrefix(rel.filePath, "/"),
		Sha1:   rel.firmware.sha1,
	})
}

// requestIDs возвращает DeviceId и PacketFlag дословно из запроса. DeviceId
// обязателен: рамка сверяет его со своим значением для тем без префикса
// divoom/2/ (0x4013eccf). Отправитель штампует в запрос то же значение
// (packet+0x44 в 0x4013f10c), поэтому эхо проходит проверку. Без числового
// DeviceId в JSON номер берётся из темы запроса.
func requestIDs(pk packets.Packet) (deviceID, packetFlag json.RawMessage) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(pk.Payload, &raw) == nil {
		deviceID, packetFlag = raw["DeviceId"], raw["PacketFlag"]
	}
	if c := deviceID; len(c) == 0 || (c[0] != '-' && (c[0] < '0' || c[0] > '9')) {
		deviceID = nil
		if m := topicDeviceID.FindStringSubmatch(pk.TopicName); m != nil {
			deviceID = json.RawMessage(m[1])
		}
	}
	return deviceID, packetFlag
}

// confirmHardware сверяет ревизию платы с проверенной. Если рамка сообщила
// другую ревизию, перед предложением обновления запрашивает у оператора
// Y/n: прошивка на непроверенной плате может превратить устройство в
// «кирпич». Неизвестная ревизия (рамка её ещё не сообщала) предложение не
// блокирует. Без способа спросить оператора предложение не отправляется.
func (h *deviceHook) confirmHardware() bool {
	hw := h.hardware.Load()
	// Ревизия неизвестна (рамка её ещё не сообщала) или совпадает с
	// проверенной — предложение уходит без вопросов.
	if hw <= 0 || hw == testedHardware {
		return true
	}
	if h.ask == nil {
		log.Printf("Board revision %d does not match the verified revision %d, and there is no way to ask the operator: update offer not sent.", hw, testedHardware)
		return false
	}
	question := fmt.Sprintf("The device reported board revision %d; the verified revision is %d.\n"+
		"WARNING: THIS FIRMWARE IS NOT VERIFIED ON THIS BOARD REVISION. RISK OF BRICKING THE DEVICE.\n"+
		"Send the update offer? [y/n]: ", hw, testedHardware)
	return h.ask(question)
}

// sendUpdateOffer отправляет предложение обновления; trigger описывает повод
// (проверка версии или подписка на DivoomAppBin) и попадает в журнал.
// PacketFlag не выдумывается: ночной запрос уходит без ожидания ответа
// (packet+0x68 нулевой в 0x4013f10c), поэтому предложение проходит как
// команда вне очереди: 0x40133d38 → 0x40135337 → событие 0x2a → задача OTA.
type pushUpdateOffer struct {
	Command          string          `json:"Command"`
	DeviceId         json.RawMessage `json:"DeviceId"`
	FileId           string          `json:"FileId"`
	Hardware         int64           `json:"Hardware"`
	PacketTimeMS     int             `json:"PacketTimeMS"`
	PacketTimeSecond int64           `json:"PacketTimeSecond"`
	Sha1             string          `json:"Sha1"`
	Software         int64           `json:"Software"`
	TarFileId        string          `json:"TarFileId"`
	TarSha1          string          `json:"TarSha1"`
}

func deviceGetTopic(deviceID json.RawMessage) string {
	return "divoom/2/" + strings.TrimSpace(string(deviceID)) + "/get"
}

func buildPushUpdate(rel *release, deviceID json.RawMessage, hardware int64, now time.Time) ([]byte, error) {
	if hardware <= 0 {
		hardware = testedHardware
	}
	return json.Marshal(pushUpdateOffer{
		Command:          "Sys/PushUpdate",
		DeviceId:         deviceID,
		FileId:           strings.TrimPrefix(rel.filePath, "/"),
		Hardware:         hardware,
		PacketTimeMS:     now.Nanosecond() / 1e6,
		PacketTimeSecond: now.Unix(),
		Sha1:             rel.firmware.sha1,
		Software:         rel.version(),
		TarFileId:        "",
		TarSha1:          "",
	})
}

func (h *deviceHook) sendUpdateOffer(deviceID, packetFlag json.RawMessage, trigger string) {
	h.sendUpdateOfferTo(offerTopic, deviceID, packetFlag, trigger)
}

func (h *deviceHook) sendUpdateOfferTo(topic string, deviceID, packetFlag json.RawMessage, trigger string) {
	if h.server != nil && h.rel == nil {
		log.Printf("%s. Initialization only: update offer suppressed.", trigger)
		return
	}
	if h.server == nil {
		log.Printf("%s. Update offer not sent: the broker or release is not configured.", trigger)
		return
	}
	if !h.confirmHardware() {
		log.Printf("Update offer not sent (%s): the operator did not confirm the board revision.", trigger)
		return
	}
	body, err := buildUpdateOffer(h.rel, deviceID, packetFlag)
	if err != nil {
		h.recordOffer(false)
		log.Printf("Failed to build the update offer: %v", err)
		return
	}
	subs := 0
	if s := h.server.Topics.Subscribers(topic); s != nil {
		subs = len(s.Subscriptions)
	}
	h.mu.Lock()
	h.stats.offerSubs = subs
	h.mu.Unlock()
	if err = h.server.Publish(topic, body, false, 0); err != nil {
		h.recordOffer(false)
		log.Printf("Failed to send the update offer: %v", err)
		return
	}
	h.recordOffer(true)
	log.Printf("Update offer sent: Version %d, subscribers %d (%s).", h.rel.version(), subs, trigger)
}

func (h *deviceHook) sendPushUpdate(deviceID json.RawMessage, trigger string) {
	if h.server != nil && h.rel == nil {
		log.Printf("%s. Initialization only: update offer suppressed.", trigger)
		return
	}
	if h.server == nil {
		log.Printf("%s. Push update not sent: the broker or release is not configured.", trigger)
		return
	}
	if !h.confirmHardware() {
		log.Printf("Push update not sent (%s): the operator did not confirm the board revision.", trigger)
		return
	}
	topic := deviceGetTopic(deviceID)
	body, err := buildPushUpdate(h.rel, deviceID, h.hardware.Load(), time.Now())
	if err != nil {
		h.recordOffer(false)
		log.Printf("Failed to build Sys/PushUpdate: %v", err)
		return
	}
	subs := 0
	if s := h.server.Topics.Subscribers(topic); s != nil {
		subs = len(s.Subscriptions)
	}
	h.mu.Lock()
	h.stats.offerSubs = subs
	h.mu.Unlock()
	if err = h.server.Publish(topic, body, false, 0); err != nil {
		h.recordOffer(false)
		log.Printf("Failed to send Sys/PushUpdate: %v", err)
		return
	}
	h.recordOffer(true)
	log.Printf("Sys/PushUpdate sent: Software %d, subscribers %d (%s).", h.rel.version(), subs, trigger)
}

func (h *deviceHook) recordOffer(ok bool) {
	h.mu.Lock()
	if ok {
		h.stats.offers++
	} else {
		h.stats.offerErrors++
	}
	h.mu.Unlock()
}

func (h *deviceHook) OnPacketSent(_ *mqtt.Client, pk packets.Packet, _ []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := &h.stats.last
	if !h.stats.online || h.stats.checks == 0 || last.session != h.stats.sessions {
		return
	}
	if pk.FixedHeader.Type == packets.Publish {
		last.sent++
		return
	}
	if pk.PacketID == 0 || pk.PacketID != last.packetID {
		return
	}
	switch {
	case last.qos == 1 && pk.FixedHeader.Type == packets.Puback:
		last.ack = "PUBACK"
	case last.qos == 2 && pk.FixedHeader.Type == packets.Pubrec && last.ack == "":
		last.ack = "PUBREC"
	case last.qos == 2 && pk.FixedHeader.Type == packets.Pubcomp && last.ack == "PUBREC":
		last.ack = "PUBCOMP"
	}
}

func (h *deviceHook) recordGET(check uint64, manifest bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if check == 0 || check != h.stats.checks {
		return
	}
	if manifest {
		h.stats.last.manifests++
	} else {
		h.stats.last.files++
	}
}

type broker struct {
	address string
	hook    *deviceHook
	cancel  context.CancelFunc
	done    chan struct{}
}

func (b *broker) close() {
	b.cancel()
	<-b.done
}

func startBroker(parent context.Context, cfg brokerConfig, rel *release, reported *atomic.Int64) (*broker, error) {
	ip, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp4", cfg.address)
	if err != nil {
		return nil, err
	}
	caps := mqtt.NewDefaultServerCapabilities()
	caps.MaximumClients = 1
	caps.MaximumPacketSize = 128 * 1024
	caps.MaximumSessionExpiryInterval = 60
	caps.MaximumClientWritesPending = 64
	caps.MaximumInflight = 64
	caps.RetainAvailable = 1 // Pixoo sets a retained Last Will during MQTT CONNECT.
	// Broker internals can include client IDs, topic names and message contents.
	// InlineClient allows the broker to publish its own update offers; inline
	// clients do not count toward MaximumClients and never connect over TCP.
	s := mqtt.New(&mqtt.Options{Capabilities: caps, InlineClient: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h := &deviceHook{reported: reported, server: s, rel: rel, pubrecDelay: pubrecBurstDelay}
	if err = s.AddHook(h, nil); err == nil {
		err = s.Serve()
	}
	if err != nil {
		ln.Close()
		s.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	b := &broker{ln.Addr().String(), h, cancel, make(chan struct{})}
	go func() {
		defer close(b.done)
		defer s.Close()
		defer ln.Close()
		stop := context.AfterFunc(ctx, func() { ln.Close() })
		defer stop()
		// Serve one configured peer at a time, including the CONNECT phase.
		for ctx.Err() == nil {
			c, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("MQTT accept loop stopped: %v", err)
				}
				return
			}
			// С указанным --device-ip принимается только его адрес; без него
			// соединение принимается с любого источника.
			if ip.IsValid() && c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap() != ip {
				c.Close()
				continue
			}
			c.SetDeadline(time.Now().Add(10 * time.Second))
			stopConn := context.AfterFunc(ctx, func() { c.Close() })
			if err := s.EstablishConnection("device", c); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
				log.Print("MQTT session ended with an error. Check the transport and connection parameters.")
			}
			stopConn()
			c.Close()
		}
	}()
	return b, nil
}
