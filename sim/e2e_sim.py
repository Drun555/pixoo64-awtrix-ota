"""Сквозная симуляция рамки Pixoo 64 против реального бинарника awtrix-ota.

Последовательность повторяет порядок шагов протокола обновления рамки:
  1. GET /Device/InitV2 с JSON-телом (метод GET, тело сохраняется сервером);
  2. MQTT CONNECT на 1883 (username=MAC, password=токен);
  3. SUBSCRIBE одним пакетом на DivoomApp, DivoomAppBin, divoom/2/<id>/get,
     divoom/2/DeviceHeart;
  4. ожидание предложения обновления в DivoomAppBin (уходит по подписке);
  5. проверка полей предложения: Command, DeviceId-эхо, Version>92078,
     относительный FileId, Sha1 из 40 hex, отсутствие UTCTime/ReturnCode;
  6. Device/Connect с Software=92078 и запрос FileV2/GetUpdateFileV3 —
     второе предложение с эхом DeviceId/PacketFlag и версией reported+1;
  7. скачивание по склеенному адресу <база><FileId> (имитация 0x4011b01b),
     побайтовое сравнение с файлом и сверка SHA-1 потока.

MQTT-клиент минимальный, на сокетах (внешних зависимостей нет).
Запуск: python3 e2e_sim.py <путь-к-awtrix-ota> <путь-к-firmware.bin>
Порты фиксированы, поэтому не от root скрипт сам уходит в unshare -rn.
"""
import hashlib
import json
import os
import shutil
import socket
import struct
import subprocess
import sys
import urllib.request

if __name__ == "__main__" and os.geteuid() != 0 and shutil.which("unshare"):
    os.execvp("unshare", ["unshare", "-rn", "sh", "-c",
                          'ip link set lo up || /sbin/ip link set lo up; exec "$0" "$@"',
                          sys.executable, os.path.abspath(__file__), *sys.argv[1:]])

binary, firmware = (sys.argv[1], sys.argv[2])
DEVICE_ID = 12345
PACKET_FLAG = 7
HOST = "127.0.0.1"
FAILURES = []


def check(name, cond, detail=""):
    status = "PASS" if cond else "FAIL"
    print(f"[{status}] {name}" + (f" — {detail}" if detail else ""))
    if not cond:
        FAILURES.append(name)


def enc_len(n):
    out = b""
    while True:
        b = n % 128
        n //= 128
        if n:
            b |= 0x80
        out += bytes([b])
        if not n:
            return out


def enc_str(s):
    b = s.encode()
    return struct.pack("!H", len(b)) + b


def mqtt_connect(sock, client_id, username, password):
    vh = enc_str("MQTT") + bytes([4, 0x02 | 0x80 | 0x40]) + struct.pack("!H", 60)
    body = vh + enc_str(client_id) + enc_str(username) + enc_str(password)
    sock.sendall(bytes([0x10]) + enc_len(len(body)) + body)


def mqtt_subscribe(sock, packet_id, topics):
    body = struct.pack("!H", packet_id)
    for t in topics:
        body += enc_str(t) + bytes([0])
    sock.sendall(bytes([0x82]) + enc_len(len(body)) + body)


def mqtt_publish(sock, topic, payload, qos=0, packet_id=0):
    body = enc_str(topic)
    if qos:
        body += struct.pack("!H", packet_id)
    body += payload
    sock.sendall(bytes([0x30 | qos]) + enc_len(len(body)) + body)


def read_packet(sock):
    head = sock.recv(1)
    if not head:
        raise EOFError("соединение закрыто")
    mult, length = 1, 0
    while True:
        b = sock.recv(1)[0]
        length += (b & 0x7F) * mult
        if not b & 0x80:
            break
        mult *= 128
    body = b""
    while len(body) < length:
        chunk = sock.recv(length - len(body))
        if not chunk:
            raise EOFError("обрыв тела пакета")
        body += chunk
    ptype = head[0] >> 4
    return ptype, head[0] & 0x0F, body


def parse_publish(flags, body):
    tlen = struct.unpack("!H", body[:2])[0]
    topic = body[2:2 + tlen].decode()
    qos = (flags >> 1) & 3
    rest = body[2 + tlen:]
    if qos:
        rest = rest[2:]  # packet id, QoS>0
    return topic, rest


def recv_publishes(sock, timeout=3.0, stop_at_other=True):
    """Собирает PUBLISH-пакеты. Останавливается на первом не-PUBLISH
    (например SUBACK после предложения) или по таймауту."""
    sock.settimeout(timeout)
    publishes, others = [], []
    try:
        while True:
            ptype, flags, body = read_packet(sock)
            if ptype == 3:
                topic, payload = parse_publish(flags, body)
                publishes.append((topic, payload))
            else:
                others.append((ptype, flags, body))
                if stop_at_other:
                    break
    except (socket.timeout, TimeoutError):
        pass
    return publishes, others


def main():
    fw_bytes = open(firmware, "rb").read()
    fw_sha1 = hashlib.sha1(fw_bytes).hexdigest()
    fw_sha256 = hashlib.sha256(fw_bytes).hexdigest()
    print(f"Прошивка: {len(fw_bytes)} байт, SHA-1 {fw_sha1}")

    proc = subprocess.Popen(
        [binary, "--firmware", firmware, "--host-ip", HOST, "--device-ip", HOST],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        encoding="utf-8", text=True)
    try:
        lines = [proc.stdout.readline().strip() for _ in range(9)]
        check("сервер стартовал", any(l.startswith("HTTP") for l in lines), str(lines[:3]))

        # --- Шаг 1: InitV2 (GET с телом) ---
        req = urllib.request.Request(
            f"http://{HOST}/Device/InitV2",
            data=json.dumps({"Command": "Device/InitV2", "DeviceType": "Divoom",
                             "DeviceId": DEVICE_ID, "PacketFlag": PACKET_FLAG,
                             "ServerType": 0}).encode(),
            headers={"Content-Type": "application/json"}, method="GET")
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with opener.open(req, timeout=5) as r:
            init = json.loads(r.read())
        check("InitV2: ReturnCode отсутствует/0", init.get("ReturnCode", 0) == 0, str(init.get("ReturnCode")))
        check("InitV2: IP = адрес сервера", init.get("IP") == HOST, str(init.get("IP")))
        check("InitV2: DeviceId эхо", init.get("DeviceId") == DEVICE_ID)
        check("InitV2: ScreenOnOff = 1", init.get("ScreenOnOff") == 1)
        check("InitV2: есть UTCTime и TimeZoneCode",
              isinstance(init.get("UTCTime"), int) and "TimeZoneCode" in init)

        # --- Шаг 2-3: MQTT CONNECT + SUBSCRIBE ---
        sock = socket.create_connection((HOST, 1883), timeout=5)
        mqtt_connect(sock, "pixoo-sim-mac-AABBCCDDEEFF", "AABBCCDDEEFF", "00000000")
        ptype, _, body = read_packet(sock)
        check("MQTT: CONNACK код 0", ptype == 2 and body[1] == 0, f"type={ptype} rc={body[1] if len(body)>1 else '?'}")

        mqtt_subscribe(sock, 1, ["DivoomApp", "DivoomAppBin",
                                 f"divoom/2/{DEVICE_ID}/get", "divoom/2/DeviceHeart"])
        # предложение может прийти до или после SUBACK (доставка асинхронна);
        # читаем оба окна и объединяем
        publishes, others = recv_publishes(sock, timeout=5.0)
        suback = next((b for p, _, b in others if p == 9), None)
        late, _ = recv_publishes(sock, timeout=1.5, stop_at_other=False)
        publishes += late
        codes = suback[2:] if suback else b""
        check("MQTT: SUBACK коды <= 2", suback is not None and all(c <= 2 for c in codes), str(codes))

        # --- Шаг 5: проверка предложения по подписке ---
        offer = None
        check("MQTT: предложение получено по подписке", len(publishes) >= 1,
              f"publish-пакетов: {len(publishes)} (темы: {[t for t, _ in publishes]})")
        if publishes:
            topic, payload = publishes[0]
            check("Предложение: тема DivoomAppBin", topic == "DivoomAppBin", topic)
            offer = json.loads(payload)
            check("Предложение: Command", offer.get("Command") == "FileV2/GetUpdateFileV3", str(offer.get("Command")))
            check("Предложение: DeviceId = номер из темы subscribe",
                  offer.get("DeviceId") == DEVICE_ID, str(offer.get("DeviceId")))
            check("Предложение: DeviceType Divoom", offer.get("DeviceType") == "Divoom")
            check("Предложение: Version > 92078",
                  isinstance(offer.get("Version"), int) and offer["Version"] > 92078, str(offer.get("Version")))
            check("Предложение: FileId относительный fw/<sha256>.bin",
                  offer.get("FileId") == f"fw/{fw_sha256}.bin", str(offer.get("FileId")))
            check("Предложение: Sha1 = SHA-1 файла (40 hex)",
                  offer.get("Sha1") == fw_sha1, str(offer.get("Sha1")))
            check("Предложение: нет UTCTime", "UTCTime" not in offer)
            check("Предложение: нет положительного ReturnCode", not offer.get("ReturnCode"))

        # --- Шаг 4+6: Device/Connect и явный запрос проверки ---
        mqtt_publish(sock, f"divoom/2/{DEVICE_ID}/set", json.dumps(
            {"Command": "Device/Connect", "DeviceType": "Divoom", "DeviceId": DEVICE_ID,
             "Hardware": 92, "Software": 92078}).encode())
        mqtt_publish(sock, f"divoom/2/{DEVICE_ID}/set", json.dumps(
            {"Command": "FileV2/GetUpdateFileV3", "DeviceType": "Divoom",
             "DeviceId": DEVICE_ID, "PacketFlag": PACKET_FLAG,
             "Hardware": 92, "IsTest": False, "Language": "CN", "UpdateFlag": 2.0}).encode(),
            packet_id=2)
        publishes2, _ = recv_publishes(sock, timeout=3.0, stop_at_other=False)
        check("MQTT: второе предложение по запросу проверки", len(publishes2) >= 1,
              f"publish-пакетов: {len(publishes2)}")
        if publishes2:
            topic, payload = publishes2[-1]
            offer2 = json.loads(payload)
            check("Предложение 2: тема DivoomAppBin", topic == "DivoomAppBin", topic)
            check("Предложение 2: DeviceId эхо из запроса", offer2.get("DeviceId") == DEVICE_ID, str(offer2.get("DeviceId")))
            check("Предложение 2: PacketFlag эхо", offer2.get("PacketFlag") == PACKET_FLAG, str(offer2.get("PacketFlag")))
            check("Предложение 2: Version > версия рамки (92078+1)",
                  offer2.get("Version") >= 92079, str(offer2.get("Version")))

        # --- Шаг 7: скачивание по база+FileId (имитация 0x4011b01b) ---
        base = f"http://{HOST}/"  # один из зашитых вариантов базы, DNS-редирект
        url = base + (offer or {}).get("FileId", f"fw/{fw_sha256}.bin")
        with opener.open(url, timeout=10) as r:
            got = r.read()
            clen = int(r.headers["Content-Length"])
        check("HTTP: Content-Length точный", clen == len(fw_bytes), f"{clen} vs {len(fw_bytes)}")
        check("HTTP: байты совпадают с файлом", got == fw_bytes, f"{len(got)} байт")
        check("HTTP: SHA-1 потока = Sha1 из предложения", hashlib.sha1(got).hexdigest() == fw_sha1)

        # статус сервера и завершение
        proc.stdin.write("status\nlast-check\nquit\n")
        proc.stdin.flush()
        print("--- статус сервера ---")
        while True:
            line = proc.stdout.readline()
            if not line:
                break
            print(line.rstrip())
    finally:
        try:
            proc.stdin.write("quit\n")
            proc.stdin.flush()
            proc.stdin.close()  # не оставлять буферизованный pipe на finalize
        except (BrokenPipeError, OSError, ValueError):
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()

    print()
    if FAILURES:
        print(f"ИТОГ: ПРОВАЛЕНО {len(FAILURES)}: {FAILURES}")
        return 1
    print("ИТОГ: все проверки пройдены")
    return 0


if __name__ == "__main__":
    sys.exit(main())