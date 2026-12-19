"""Check the CLI's InitV2 broker address on loopback with a real MQTT client.

Порты 80, 443 и 1883 фиксированы, поэтому без root скрипт сам перезапускается в
user+net namespace с поднятым loopback (unshare -rn). Запуск:
    python3 discovery_smoke.py BIN FIRMWARE
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

if __name__ == "__main__" and os.geteuid() != 0 and shutil.which("unshare"):
    os.execvp("unshare", ["unshare", "-rn", "sh", "-c",
                          'ip link set lo up || /sbin/ip link set lo up; exec "$0" "$@"',
                          sys.executable, os.path.abspath(__file__), *sys.argv[1:]])

binary, firmware = (Path(arg).resolve() for arg in sys.argv[1:])
http = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def check(folder):
    args = [str(binary), '--firmware', str(firmware), '--host-ip', '127.0.0.1',
            '--device-ip', '127.0.0.1']
    env = dict(os.environ, HOME=folder, XDG_CONFIG_HOME=folder, TZ='UTC')
    payload = json.dumps({'Command': 'Device/InitV2', 'DeviceType': 'Divoom',
                          'DeviceId': 7, 'PacketFlag': 42, 'IP': '127.0.0.99',
                          'DeviceMacAddr': 'PRIVATE-TEST-MARKER'}).encode()
    with tempfile.TemporaryFile() as logs:
        proc = subprocess.Popen(args, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=logs, encoding='utf-8')

        def command(name):
            print(name, file=proc.stdin, flush=True)
            return proc.stdout.readline()

        try:
            lines = [proc.stdout.readline().strip() for _ in range(9)]
            if not lines[7]:
                logs.seek(0)
                raise RuntimeError(logs.read().decode())
            assert 'MQTT TCP 127.0.0.1:1883' in lines[6], lines
            origin = lines[4].split()[-1].rsplit('/', 1)[0]
            assert origin.startswith('http://127.0.0.1'), origin
            request = urllib.request.Request(origin + '/Device/InitV2', data=payload, method="GET",
                                             headers={'Content-Type': 'application/json'})
            before = int(time.time())
            with http.open(request, timeout=5) as res:
                raw = res.read()
                assert int(res.headers['Content-Length']) == len(raw)
                assert not res.headers.get('Transfer-Encoding')
                reply = json.loads(raw)
            assert reply['IP'] == '127.0.0.1' and reply['PacketFlag'] == 42
            assert reply['DeviceId'] == 7 and reply['Command'] == 'Device/InitV2'
            assert before <= reply['UTCTime'] <= int(time.time())
            assert 'FileId' not in reply and 'DeviceToken' not in reply
            assert b'PRIVATE-TEST-MARKER' not in raw
            # The only broker reached by the test is the listener just created above.
            subprocess.run(['mosquitto_pub', '-h', reply['IP'], '-p', '1883',
                            '-V', 'mqttv311', '-q', '1', '-t', 'test/state', '-m', '{}'],
                           check=True, timeout=5, env=env)
            status = command('status')
            assert 'InitV2 replies 1' in status and 'manifests 0, files 0' in status, status
            assert 'MQTT sessions 1' in status and 'publications 1, version checks 0' in status
            print('quit', file=proc.stdin, flush=True)
            assert proc.wait(timeout=5) == 0
            logs.seek(0)
            assert b'PRIVATE-TEST-MARKER' not in logs.read()
            print('InitV2 OK (MQTT 3.1.1 QoS 1), IP=' + reply['IP'])
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()


with tempfile.TemporaryDirectory() as tmp:
    check(tmp)