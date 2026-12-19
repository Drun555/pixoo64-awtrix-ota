package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"
)

const initCommand = "Device/InitV2"
const initPath = "/" + initCommand
const clientMQTTPort = 1883

// defaultDeviceID is returned in Device/InitV2 when the Pixoo sends DeviceId 0
// on boot, so the device subscribes to a non-zero divoom/2/<id>/get topic.
const defaultDeviceID int32 = 100001

// Only an explicitly configured local peer may request the MQTT address.
// Binding a broker alone does not enable discovery.
type discovery struct {
	addr netip.Addr
	sent atomic.Uint64
}

// Fixed offsets use POSIX TZ signs, the opposite of the UTC offset.
// Recompute the host offset per request, including any seasonal change.
func clockZone(offset int) string {
	sign := "+"
	if offset > 0 {
		sign = "-"
	} else {
		offset = -offset
	}
	if offset == 0 {
		return "GMT0"
	}
	zone := fmt.Sprintf("GMT%s%d", sign, offset/3600)
	if minutes := offset / 60 % 60; minutes != 0 {
		zone += fmt.Sprintf(":%02d", minutes)
	}
	return zone
}

// Ignore unneeded device properties. Never store or echo the request body,
// device MAC, account information or tokens.
type initRequest struct {
	Command    string
	DeviceType string
	DeviceID   int32 `json:"DeviceId"`
	PacketFlag int32
	ServerType int32
}

type initReply struct {
	Command      string
	ReturnCode   int
	IP           string
	DeviceID     int32 `json:"DeviceId"`
	PacketFlag   int32
	ServerType   int32
	UTCTime      int64
	TimeZone     int
	TimeZoneCode string
	ScreenOnOff  int
}

func (d *discovery) serve(w http.ResponseWriter, r *http.Request, now time.Time) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// In ota_1 the HTTP method is zero (GET) even though a JSON body
	// with a known Content-Length is sent. Also accept conventional POST.
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Request Too Large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Bad Request", http.StatusBadRequest)
		}
		return false
	}
	var req initRequest
	if json.Unmarshal(raw, &req) != nil || req.Command != initCommand ||
		(req.DeviceType != "" && req.DeviceType != "Divoom") || req.DeviceID < 0 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return false
	}
	_, offset := now.Zone()
	deviceID := req.DeviceID
	if deviceID == 0 {
		deviceID = defaultDeviceID
	}
	// In ota_1 an omitted ScreenOnOff can enter the display-off branch.
	reply := initReply{
		Command: initCommand, IP: d.addr.String(), DeviceID: deviceID,
		PacketFlag: req.PacketFlag, ServerType: req.ServerType, UTCTime: now.Unix(),
		TimeZone: offset, TimeZoneCode: clockZone(offset), ScreenOnOff: 1,
	}
	body, err := json.Marshal(reply)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if n, err := w.Write(body); err == nil && n == len(body) {
		d.sent.Add(1)
		return true
	}
	return false
}

func (d *discovery) status() string {
	if d == nil {
		return ""
	}
	return fmt.Sprintf(" | InitV2 replies %d, broker for Pixoo %s:%d", d.sent.Load(), d.addr, clientMQTTPort)
}
