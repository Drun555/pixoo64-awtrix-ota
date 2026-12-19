"""Independent HTTP and MQTT loopback checks. No simulated OTA installation.

Порты 80, 443 и 1883 фиксированы, поэтому без root скрипт сам перезапускается в
user+net namespace с поднятым loopback (unshare -rn). Запуск:
    python3 mqtt_smoke.py BIN FIRMWARE
"""
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request
from pathlib import Path

if __name__ == "__main__" and os.geteuid() != 0 and shutil.which("unshare"):
    os.execvp("unshare", ["unshare", "-rn", "sh", "-c",
                          'ip link set lo up || /sbin/ip link set lo up; exec "$0" "$@"',
                          sys.executable, os.path.abspath(__file__), *sys.argv[1:]])

binary, firmware = (Path(arg).resolve() for arg in sys.argv[1:])
http = urllib.request.build_opener(urllib.request.ProxyHandler({}))

def exercise():
    # Креды рамки: MAC в качестве имени, DeviceToken в качестве пароля.
    # Брокер без аутентификации и принимает и такие, и любые другие.
    client = ["mosquitto_pub", "-h", "127.0.0.1", "-V", "mqttv311",
              "-u", "AA:BB:CC:DD:EE:FF", "-P", "00000000", "-t", "test/state", "-q", "1"]
    proc = subprocess.Popen([str(binary), "--firmware", str(firmware), "--host-ip", "127.0.0.1",
                             "--device-ip", "127.0.0.1"],
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE, encoding="utf-8")
    def command(name):
        print(name, file=proc.stdin, flush=True)
        return proc.stdout.readline()
    try:
        lines = [proc.stdout.readline().strip() for _ in range(9)]
        assert lines[2].startswith("HTTP   127.0.0.1:80"), lines
        assert lines[6].startswith("MQTT TCP 127.0.0.1:1883"), lines
        url = lines[4].split()[-1]
        # All HTTP requests are made by this test, before the MQTT check.
        assert "No version-check requests yet." in command("last-check")
        with http.open(url, timeout=5) as res:
            path = json.load(res)["FileId"]
        assert "HTTP paused" in command("pause")
        try:
            http.open(path, timeout=5)
        except urllib.error.HTTPError as ex:
            assert ex.code == 503
        else:
            raise AssertionError("pause ignored")
        assert "HTTP active" in command("resume")
        with http.open(path, timeout=5) as res:
            assert res.read() == firmware.read_bytes()
        # The frame subscribes to DivoomAppBin right after connecting; the
        # broker answers with an update offer immediately, without a version
        # check and without the 02:00-03:59 filter. Both topics go in one
        # SUBSCRIBE, exactly like the real frame does.
        env = dict(os.environ, HOME=str(tempfile.gettempdir()))
        sub_cmd = ["mosquitto_sub", "-h", "127.0.0.1", "-V", "mqttv311",
                   "-u", "AA:BB:CC:DD:EE:FF", "-P", "00000000",
                   "-t", "DivoomAppBin", "-t", "divoom/2/42/get",
                   "-C", "1", "-W", "5", "-F", "%p"]
        sub = subprocess.run(sub_cmd, capture_output=True, text=True, timeout=10, env=env)
        assert sub.returncode == 0, sub.stderr
        offer = json.loads(sub.stdout)
        assert offer["Command"] == "FileV2/GetUpdateFileV3" and offer["DeviceType"] == "Divoom", offer
        assert offer["DeviceId"] == 42 and offer["Version"] == 92079, offer
        want_file = "fw/" + hashlib.sha256(firmware.read_bytes()).hexdigest() + ".bin"
        assert offer["FileId"] == want_file, offer
        assert "UTCTime" not in offer and "ReturnCode" not in offer, offer
        # The check message mirrors a real frame: DeviceId and PacketFlag are
        # echoed back into the update offer.
        for msg in ("{}", '{"DeviceType":"Divoom","Command":"FileV2/GetUpdateFileV3","DeviceId":7,"PacketFlag":3}'):
            subprocess.run([*client, "-m", msg], check=True, timeout=5, env=env)
        check = command("last-check")
        print(check.strip())
        assert "QoS 1" in check and "MQTT acknowledgement PUBACK" in check, check
        assert "outgoing PUBLISH in this session after the request 0" in check, check
        # Two offers: one on subscribe, one on the version check. The
        # subscriber from the subscribe phase is gone, so none is relayed now.
        assert "update offers 2, errors 0, subscribers at send time 0" in check, check
        assert "manifests 0, files 0" in check, check
        status = command("status")
        print(lines[6], status.strip())
        assert "MQTT sessions 3" in status and "publications 2, version checks 1" in status
        assert "update offers 2" in status
        assert "manifests 1, files 1" in status
        print("quit", file=proc.stdin, flush=True)
        assert proc.wait(timeout=5) == 0
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()

exercise()