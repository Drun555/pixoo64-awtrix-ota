"""Reproducible cross-platform packages. Run with Python 3 and Go >=1.22."""
import hashlib
import os
from pathlib import Path
import subprocess
import zipfile

os.chdir(Path(__file__).resolve().parent)
out = Path("dist")
out.mkdir(exist_ok=True)
env = dict(os.environ, CGO_ENABLED="0", GOWORK="off")
subprocess.run(["go", "test", "-trimpath", "-count=1", "./..."], env=env, check=True)
subprocess.run(["go", "vet", "./..."], env=env, check=True)
checks = []

def package(name, entries):
    target = out / (name + ".zip")
    with zipfile.ZipFile(target, "w") as archive:
        for path, is_executable in entries:
            entry = zipfile.ZipInfo(path.name)
            entry.create_system = 3
            entry.external_attr = (0o100755 if is_executable else 0o100644) << 16
            archive.writestr(entry, path.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)
    checks.append(hashlib.sha256(target.read_bytes()).hexdigest() + "  " + target.name)
    print(target, flush=True)

for system in ("linux", "windows", "darwin"):
    for cpu in ("amd64", "arm64"):
        name = "awtrix-ota-" + ("macos" if system == "darwin" else system) + "-" + cpu
        binary = out / name / ("awtrix-ota.exe" if system == "windows" else "awtrix-ota")
        binary.parent.mkdir(exist_ok=True)
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
                        "-o", str(binary), "."], env=dict(env, GOOS=system, GOARCH=cpu), check=True)
        package(name, [(binary, True), (Path("README.md"), False), (Path("THIRD_PARTY.txt"), False)])
package("awtrix-ota-source", [(Path(p), False) for p in
        ("README.md", "THIRD_PARTY.txt", "go.mod", "go.sum", "main.go", "image.go",
         "https.go", "https_test.go", "transfer.go", "transfer_test.go",
         "console.go", "mqtt.go", "discovery.go", "dns.go", "main_test.go", "mqtt_test.go",
         "discovery_test.go", "dns_test.go", "hw92_test.go", "discovery_smoke.py", "build.py", "smoke.py", "mqtt_smoke.py")])
(out / "SHA256SUMS.txt").write_bytes(("\n".join(checks) + "\n").encode())
