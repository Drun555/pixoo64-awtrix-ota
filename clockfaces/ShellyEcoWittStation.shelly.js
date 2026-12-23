// ShellyEcoWittStation.shelly.js - companion script for ShellyEcoWittStation.ax
//
// Runs on a Shelly BLU Gateway (or any Gen2+ Shelly with Bluetooth). It
// listens to an Ecowitt WS90 weather station (BTHome v2 over BLE), keeps the
// latest value of each measurement and serves it as JSON over HTTP:
//
//   GET http://<shelly-ip>/script/<script-id>/weather
//
//   {"now": 1796830000, "rssi": -60, "last_packet_ts": 1796829995,
//    "values": {"temperature": {"v": 15.1, "ts": 1796829995}, ...},
//    "wind_10min": {"avg": 0.8, "gust_max": 2.1, "n": 64}}
//
// Setup: Shelly web UI > Scripts > Create script, paste this file, set
// CONFIG.mac below to your station's Bluetooth MAC address (shown in the
// Shelly app or any BLE scanner), save, start it and enable "Run on startup".
// The script id is the number shown in the Scripts list (1 for the first one).
//
// The station splits its data across several packet types, so every value
// carries its own timestamp. wind_10min is a moving 600 s window: average wind
// speed (first 0x44 object) and highest gust (second 0x44 object), so no gust
// is lost between two reads.

let CONFIG = {
  mac: "", // e.g. "08:b9:5f:12:34:56"
  windWindowS: 600,
  debug: false
};

let BTHOME_SVC_ID_STR = "fcd2";

let uint8 = 0;
let int8 = 1;
let uint16 = 2;
let int16 = 3;
let uint24 = 4;
let int24 = 5;
let skip4 = 6;

// BTHome v2 objects sent by the WS90. n === null: decoded and ignored.
let BTH = {};
BTH[0x00] = { n: "pid", t: uint8 };
BTH[0x01] = { n: "battery", t: uint8 };
BTH[0x04] = { n: "pressure", t: uint24, f: 0.01 };
BTH[0x05] = { n: "illuminance", t: uint24, f: 0.01 };
BTH[0x08] = { n: "dew_point", t: int16, f: 0.01 };
BTH[0x0c] = { n: "voltage", t: uint16, f: 0.001 };
BTH[0x20] = { n: "rain", t: uint8 };
BTH[0x2e] = { n: "humidity", t: uint8 };
BTH[0x44] = { n: "wind", t: uint16, f: 0.01 };
BTH[0x45] = { n: "temperature", t: int16, f: 0.1 };
BTH[0x46] = { n: "uv", t: uint8, f: 0.1 };
BTH[0x5e] = { n: "wind_direction", t: uint16, f: 0.01 };
BTH[0x5f] = { n: "precipitation", t: uint16, f: 0.1 };
BTH[0xf0] = { n: null, t: uint16 };
BTH[0xf1] = { n: null, t: skip4 };
BTH[0xf2] = { n: null, t: uint24 };

function getByteSize(type) {
  if (type === uint8 || type === int8) return 1;
  if (type === uint16 || type === int16) return 2;
  if (type === uint24 || type === int24) return 3;
  if (type === skip4) return 4;
  return 255;
}

function utoi(num, bitsz) {
  let mask = 1 << (bitsz - 1);
  return num & mask ? num - (1 << bitsz) : num;
}

function readValue(type, buffer) {
  if (buffer.length < getByteSize(type)) return null;
  if (type === skip4) return 0;
  let u8 = buffer.at(0);
  if (type === uint8) return u8;
  if (type === int8) return utoi(u8, 8);
  let u16 = 0xffff & ((buffer.at(1) << 8) | u8);
  if (type === uint16) return u16;
  if (type === int16) return utoi(u16, 16);
  let u24 = 0x00ffffff & ((buffer.at(2) << 16) | (buffer.at(1) << 8) | u8);
  if (type === uint24) return u24;
  if (type === int24) return utoi(u24, 24);
  return null;
}

// Returns a list of [name, value], or null if it is not unencrypted BTHome v2.
// An object can appear twice (0x44 wind speed and gust), hence a list.
function unpack(buffer) {
  if (typeof buffer !== "string" || buffer.length === 0) return null;
  let dib = buffer.at(0);
  if (dib & 0x1) return null;
  if (dib >> 5 !== 2) return null;
  buffer = buffer.slice(1);

  let out = [];
  while (buffer.length > 0) {
    let id = buffer.at(0);
    let bth = BTH[id];
    if (typeof bth === "undefined") {
      print("weather: unknown BTHome object " + JSON.stringify(id));
      break;
    }
    buffer = buffer.slice(1);
    let value = readValue(bth.t, buffer);
    if (value === null) break;
    if (typeof bth.f !== "undefined") value = value * bth.f;
    if (bth.n !== null) out.push([bth.n, value]);
    buffer = buffer.slice(getByteSize(bth.t));
  }
  return out;
}

let state = {
  rssi: null,
  lastPacketTs: null,
  lastRaw: null,
  values: {},
  wind: [] // [ts, speed|null, gust|null]
};

// null until the gateway has synced its clock (SNTP) after booting.
function nowS() {
  let t = Shelly.getComponentStatus("sys").unixtime;
  return typeof t === "number" ? t : null;
}

function pruneWind(now) {
  let limit = now - CONFIG.windWindowS;
  let i = 0;
  while (i < state.wind.length && state.wind[i][0] < limit) i++;
  if (i > 0) state.wind = state.wind.slice(i);
}

function onScan(event, result) {
  if (event !== BLE.Scanner.SCAN_RESULT) return;
  if (typeof result.addr !== "string") return;
  if (result.addr.toLowerCase() !== CONFIG.mac) return;
  if (!result.service_data) return;
  let raw = result.service_data[BTHOME_SVC_ID_STR];
  if (typeof raw !== "string") return;
  // Without a clock values cannot be timestamped nor the wind window pruned.
  let now = nowS();
  if (now === null) return;
  // The gateway delivers the same advertisement several times.
  if (raw === state.lastRaw) return;
  state.lastRaw = raw;

  let fields = unpack(raw);
  if (fields === null) return;

  state.rssi = result.rssi;
  state.lastPacketTs = now;

  let speed = null;
  let gust = null;
  let windSeen = 0;
  for (let i = 0; i < fields.length; i++) {
    let name = fields[i][0];
    let value = fields[i][1];
    if (name === "pid") continue;
    if (name === "wind") {
      if (windSeen === 0) {
        name = "wind_speed";
        speed = value;
      } else {
        name = "wind_gust";
        gust = value;
      }
      windSeen++;
    }
    state.values[name] = { v: value, ts: now };
  }

  if (speed !== null || gust !== null) {
    state.wind.push([now, speed, gust]);
  }
  pruneWind(now);

  if (CONFIG.debug) print("weather:", JSON.stringify(fields));
}

function windSummary(now) {
  pruneWind(now);
  let sum = 0;
  let n = 0;
  let gustMax = null;
  for (let i = 0; i < state.wind.length; i++) {
    let s = state.wind[i];
    if (s[1] !== null) {
      sum += s[1];
      n++;
    }
    if (s[2] !== null && (gustMax === null || s[2] > gustMax)) gustMax = s[2];
  }
  return { avg: n > 0 ? sum / n : null, gust_max: gustMax, n: n };
}

function onHttp(_request, response) {
  let now = nowS();
  response.headers = [["Content-Type", "application/json"]];
  if (now === null) {
    response.code = 503;
    response.body = JSON.stringify({ error: "clock not synced yet" });
    response.send();
    return;
  }
  response.code = 200;
  response.body = JSON.stringify({
    now: now,
    rssi: state.rssi,
    last_packet_ts: state.lastPacketTs,
    values: state.values,
    wind_10min: windSummary(now)
  });
  response.send();
}

function init() {
  if (CONFIG.mac === "") {
    print("weather: set CONFIG.mac to your WS90 Bluetooth address");
    return;
  }
  CONFIG.mac = CONFIG.mac.toLowerCase();
  if (!BLE.Scanner.isRunning()) {
    let ok = BLE.Scanner.Start({ duration_ms: BLE.Scanner.INFINITE_SCAN, active: false });
    if (!ok) {
      print("weather: could not start the BLE scanner");
      return;
    }
  }
  BLE.Scanner.Subscribe(onScan);
  HTTPServer.registerEndpoint("weather", onHttp);
  print("weather: listening to " + CONFIG.mac);
}

init();
