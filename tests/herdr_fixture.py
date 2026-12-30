"""Verified Herdr release for native CI and the optional Codex daemon tests."""
import hashlib
from pathlib import Path
import platform
import subprocess
import sys

VERSION = "0.9.5"
SHA256 = {
    "linux-x86_64": "14d9e8bc8b4a9e0118d77c32266f76d461f09b40342eb23752960bd89f59929d",
    "linux-aarch64": "17d7536f2da50859523680ef279dffcac8e4a235f4e46fe8da6c2ec44141897c",
    "macos-x86_64": "5fb0a908ec7f6745e3e245738b06bfad56c46391c391ab3c0955fbead01f1369",
    "macos-aarch64": "fb77c2232a05a8035421382c894392f4174e4e38a18e48af3dd0290157c3a7e2",
}


def asset():
    system = {"Darwin": "macos", "Linux": "linux"}[platform.system()]
    machine = platform.machine()
    return system + "-" + ("aarch64" if machine == "arm64" else machine)


def verify(binary):
    if hashlib.sha256(binary.read_bytes()).hexdigest() != SHA256[asset()]:
        raise SystemExit(f"Expected the official Herdr {VERSION} {asset()} binary")


if __name__ == "__main__":
    binary = Path(sys.argv[1]) / "herdr"
    url = f"https://github.com/herdrdev/herdr/releases/download/v{VERSION}/herdr-{asset()}"
    with binary.open("xb") as output:
        subprocess.run(["curl", "-fsSL", "--retry", "3", "--max-time", "90", url], stdout=output, check=True)
    verify(binary)
    binary.chmod(0o700)
    if subprocess.check_output([binary, "--version"], text=True, timeout=10).strip() != "herdr " + VERSION:
        raise SystemExit("Unexpected Herdr version")
    print(binary)
