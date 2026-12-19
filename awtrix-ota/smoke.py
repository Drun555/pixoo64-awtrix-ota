"""HTTP loopback checks with a supplied image.

Порты 80, 443 и 1883 фиксированы, поэтому без root скрипт сам перезапускается в
user+net namespace с поднятым loopback (unshare -rn). Запуск:
    python3 smoke.py BIN FIRMWARE [--console]
"""
import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import urllib.request
from pathlib import Path

if __name__ == "__main__" and os.geteuid() != 0 and shutil.which("unshare"):
    os.execvp("unshare", ["unshare", "-rn", "sh", "-c",
                          'ip link set lo up || /sbin/ip link set lo up; exec "$0" "$@"',
                          sys.executable, os.path.abspath(__file__), *sys.argv[1:]])

binary, firmware = (Path(arg).resolve() for arg in sys.argv[1:3])
restricted = sys.argv[3:] == ["--console"]
options = ["--device-ip", "127.0.0.1"] if restricted else []
expected = firmware.read_bytes()
http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
proc = subprocess.Popen([str(binary), "--firmware", str(firmware), "--host-ip", "127.0.0.1", *options],
                        stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                        encoding="utf-8")
try:
    lines = [proc.stdout.readline().strip() for _ in range(9)]
    assert lines[2].startswith("HTTP   127.0.0.1:80"), lines
    assert lines[6].startswith("MQTT TCP 127.0.0.1:1883"), lines
    url = lines[4].split()[-1]
    assert url.startswith("http://127.0.0.1/"), lines
    if restricted:
        assert url.endswith("/divoom_update_info.json"), lines
    with http.open(url, timeout=5) as r:
        raw = r.read()
        assert int(r.headers["Content-Length"]) == len(raw)
        assert not r.headers.get("Transfer-Encoding")
        obj = json.loads(raw)
    # Версия определяется автоматически: минимум, проходящий проверку рамки.
    assert obj["Version"] == 92079 and obj["Sha1"] == hashlib.sha1(expected).hexdigest(), obj
    assert obj["FileId"].startswith("http://127.0.0.1/fw/"), obj
    assert len(obj["FileId"].encode()) < 128
    for _ in range(2):
        with http.open(obj["FileId"], timeout=8) as r:
            assert r.status == 200 and int(r.headers["Content-Length"]) == len(expected)
            assert not r.headers.get("Content-Encoding") and not r.headers.get("Transfer-Encoding")
            data = b"".join(iter(lambda: r.read(1024), b""))
            assert data == expected
    if restricted:
        print("status", file=proc.stdin, flush=True)
        status = proc.stdout.readline()
        assert "manifests 1, files 2" in status, status
        print(status.strip())
        print("quit", file=proc.stdin, flush=True)
        assert proc.wait(timeout=5) == 0
    print("OK", len(data), hashlib.sha256(data).hexdigest())
finally:
    if proc.poll() is None:
        proc.send_signal(signal.SIGINT)
        try:
            assert proc.wait(timeout=5) == 0
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise