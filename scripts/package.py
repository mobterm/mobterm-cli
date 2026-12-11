#!/usr/bin/env python3
"""Build or verify reproducible, standalone release archives."""
import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile

ROOT = Path(__file__).resolve().parents[1]
TARGETS = [(system, arch) for system in ("linux", "darwin") for arch in ("amd64", "arm64")]
DOCUMENTS = ("LICENSE", "README.md", "THIRD_PARTY.md")


def archive_name(version, system, arch):
    return f"mobterm-cli_{version}_{system}_{arch}.tar.gz"


def build(out, version, commit):
    out.mkdir(parents=True, exist_ok=True)
    checksums = []
    for system, arch in TARGETS:
        path = out / archive_name(version, system, arch)
        binary = out / f".mobterm-cli-{system}-{arch}"
        env = dict(os.environ, GOOS=system, GOARCH=arch, CGO_ENABLED="0")
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags",
                        f"-s -w -X main.version={version} -X main.commit={commit}",
                        "-o", str(binary), "."], cwd=ROOT, env=env, check=True)
        metadata = dict(version=version, commit=commit, os=system, arch=arch, install_index=1, runtime_install=1)
        entries = [("mobterm-cli", binary.read_bytes(), 0o755)]
        entries.extend((doc, (ROOT / doc).read_bytes(), 0o644) for doc in DOCUMENTS)
        entries.append(("build-info.json", json.dumps(metadata, sort_keys=True).encode() + b"\n", 0o644))
        with path.open("wb") as raw, gzip.GzipFile(fileobj=raw, mode="wb", mtime=0, filename="") as zipped:
            with tarfile.open(fileobj=zipped, mode="w") as archive:
                for name, data, mode in entries:
                    info = tarfile.TarInfo(name)
                    info.size, info.mode = len(data), mode
                    archive.addfile(info, io.BytesIO(data))
        binary.unlink()
        checksums.append(f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n")
    (out / "checksums.txt").write_text("".join(checksums))


def verify(out, version, commit, *, exact_files):
    names = {archive_name(version, system, arch) for system, arch in TARGETS}
    expected_files = names | {"checksums.txt"}
    if exact_files and {path.name for path in out.iterdir()} != expected_files:
        raise ValueError("distribution must contain exactly the four expected archives and checksums.txt")
    for name in expected_files:
        path = out / name
        if path.is_symlink() or not path.is_file():
            raise ValueError(f"distribution member must be a regular file: {name}")

    expected = sorted(f"{hashlib.sha256((out / name).read_bytes()).hexdigest()}  {name}" for name in names)
    if sorted((out / "checksums.txt").read_text().splitlines()) != expected:
        raise ValueError("checksums.txt does not match the four archives")

    for system, arch in TARGETS:
        path = out / archive_name(version, system, arch)
        with tarfile.open(path, "r:gz") as archive:
            if archive.getnames() != ["mobterm-cli", *DOCUMENTS, "build-info.json"]:
                raise ValueError(f"{path.name}: unexpected archive members")
            for member in archive.getmembers():
                mode = 0o755 if member.name == "mobterm-cli" else 0o644
                if not member.isfile() or member.mode != mode or not member.size:
                    raise ValueError(f"{path.name}: invalid {member.name} type, permissions or size")
            for doc in DOCUMENTS:
                if archive.extractfile(doc).read() != (ROOT / doc).read_bytes():
                    raise ValueError(f"{path.name}: {doc} differs from the checked-out source")
            metadata = json.load(archive.extractfile("build-info.json"))
            if metadata != dict(version=version, commit=commit, os=system, arch=arch, install_index=1, runtime_install=1):
                raise ValueError(f"{path.name}: incorrect build-info.json")
    print(f"Verified four archives for {version} at {commit}")
    for line in expected:
        print(line)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--output", default="dist", type=Path)
    parser.add_argument("--verify-only", action="store_true", help="check existing archives without rebuilding")
    args = parser.parse_args()
    if not re.fullmatch(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)", args.version):
        parser.error("version must be vX.Y.Z")
    if not re.fullmatch(r"[0-9a-f]{40}", args.commit):
        parser.error("commit must be a full SHA")
    if not args.verify_only:
        build(args.output.resolve(), args.version, args.commit)
    verify(args.output.resolve(), args.version, args.commit, exact_files=args.verify_only)
