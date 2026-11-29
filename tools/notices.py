"""Writes the licence notices for the native programs in the Portal installer.

    python tools/notices.py <Rust notices> [<Cast helper notices>]

Reads `cargo metadata` for the Windows target, walks what portal-http and
portal-launcher link (build-only and test-only crates are left out), and
collects each crate's licence files from its downloaded source. Identical
texts are printed once, under every crate that carries them.

When requested, the Go dependency packages are listed with the Cast helper's
build settings and their licences are collected from the source directories.
"""

from __future__ import annotations

import hashlib
import json
import os
import subprocess
import sys
from pathlib import Path

ROOTS = ("portal-http", "portal-launcher")
TARGET = "x86_64-pc-windows-msvc"
NAMES = ("license", "licence", "copying", "notice", "unlicense", "copyright")


def metadata(root: Path) -> dict:
    out = subprocess.run(
        ["cargo", "metadata", "--format-version", "1", "--locked", "--filter-platform", TARGET],
        cwd=root,
        check=True,
        capture_output=True,
        text=True,
        encoding="utf-8",
    )
    return json.loads(out.stdout)


def linked(meta: dict) -> list[dict]:
    """The packages the two programs link, apart from Portal's own."""
    packages = {package["id"]: package for package in meta["packages"]}
    nodes = {node["id"]: node for node in meta["resolve"]["nodes"]}
    own = set(meta["workspace_members"])
    todo = [pid for pid in own if packages[pid]["name"] in ROOTS]
    seen: set[str] = set()
    while todo:
        pid = todo.pop()
        if pid in seen:
            continue
        seen.add(pid)
        for dep in nodes[pid]["deps"]:
            kinds = {kind.get("kind") for kind in dep.get("dep_kinds", [])}
            # None is an ordinary dependency; "build" and "dev" are not linked.
            if None in kinds:
                todo.append(dep["pkg"])
    found = [packages[pid] for pid in seen if pid not in own]
    return sorted(found, key=lambda package: (package["name"].lower(), package["version"]))


def licence_files_in(folder: Path, names: tuple[str, ...] = NAMES) -> list[Path]:
    return [
        path
        for path in sorted(folder.iterdir())
        if path.is_file() and path.name.lower().startswith(names)
    ]


def licence_files(package: dict) -> list[Path]:
    folder = Path(package["manifest_path"]).parent
    files = licence_files_in(folder)
    named = package.get("license_file")
    if named and (folder / named).is_file() and (folder / named) not in files:
        files.append(folder / named)
    return files


def write_cast_notices(root: Path, output: Path) -> None:
    cast = root / "tools" / "cast"
    env = dict(os.environ, CGO_ENABLED="0")
    go = {"cwd": cast, "env": env, "encoding": "utf-8"}
    goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], **go).strip())
    template = (
        "{{if .Module}}{{if not .Module.Main}}"
        "{{.Module.Path}} {{.Module.Version}}|{{.Dir}}|{{.Module.Dir}}{{end}}"
        "{{else if .Standard}}Go standard library|{{.Dir}}|{{end}}"
    )
    packages = subprocess.check_output(
        ["go", "list", "-deps", "-mod=readonly", "-f", template, "."], **go
    )
    names = (*NAMES, "patents")
    groups: dict[str, set[Path]] = {"Go standard library": set(licence_files_in(goroot, names))}
    scanned: dict[Path, list[Path]] = {}
    for line in packages.splitlines():
        if not line:
            continue
        label, directory, boundary = line.split("|")
        folder = Path(directory)
        base = Path(boundary) if boundary else goroot
        files = groups.setdefault(label, set())
        while folder.is_relative_to(base):
            if folder not in scanned:
                scanned[folder] = licence_files_in(folder, names)
            files.update(scanned[folder])
            if folder == base:
                break
            folder = folder.parent

    out = ["Portal Cast helper third-party notices"]
    for label, files in sorted(groups.items(), key=lambda entry: entry[0].lower()):
        if not files:
            raise RuntimeError(f"No licence files found for {label}")
        out += ["", "=" * 78, label, "=" * 78]
        for path in sorted(files):
            text = path.read_text(encoding="utf-8", errors="replace").strip()
            out += ["", text]
    output.write_text("\n".join(out) + "\n", encoding="utf-8", newline="\r\n")
    print(f"    Cast helper notices for {len(groups)} Go dependencies")


def main() -> int:
    if len(sys.argv) not in (2, 3):
        print(__doc__, file=sys.stderr)
        return 2
    root = Path(__file__).resolve().parent.parent
    texts: dict[str, str] = {}
    users: dict[str, list[str]] = {}
    rows: list[str] = []
    bare: list[str] = []
    for package in linked(metadata(root)):
        label = f"{package['name']} {package['version']}"
        licence = package.get("license") or "see its licence file"
        home = package.get("repository") or package.get("homepage") or ""
        rows.append(f"  {label}  ({licence})  {home}".rstrip())
        files = licence_files(package)
        if not files:
            bare.append(label)
        for path in files:
            text = path.read_text(encoding="utf-8", errors="replace").replace("\r\n", "\n").strip()
            if not text:
                continue
            key = hashlib.sha256(" ".join(text.split()).encode("utf-8")).hexdigest()
            texts.setdefault(key, text)
            users.setdefault(key, [])
            if label not in users[key]:
                users[key].append(label)
    if not rows:
        print("No linked crates were found.", file=sys.stderr)
        return 1
    rule = "=" * 78
    out = [
        "Portal third-party notices",
        "",
        "portal.exe and portal-launcher.exe are built with the open-source Rust",
        "crates listed here. Each is used under the licence named beside it, and",
        "the licence texts those crates carry follow the list.",
        "",
        "hls.js has its own notice in vendor\\hls.js.LICENSE.txt, and the Remedy Sans,",
        "Remedy Sans UI, Ahmi Pixel and AhmiPrint typefaces in the *.LICENSE.txt files",
        "beside it. ffmpeg and Kodi are separate programs that setup downloads,",
        "each with its own licence. The optional Cast helper has its own notice",
        "in cast\\THIRD-PARTY-NOTICES.txt.",
        "",
        *rows,
    ]
    if bare:
        out += ["", "These crates ship no licence file of their own; the licence named above applies:", ""]
        out += [f"  {label}" for label in bare]
    for key, text in sorted(texts.items(), key=lambda item: users[item[0]][0].lower()):
        out += ["", rule, "Used by: " + ", ".join(users[key]), rule, "", text]
    Path(sys.argv[1]).write_text("\n".join(out) + "\n", encoding="utf-8", newline="\r\n")
    print(f"    {len(rows)} crates, {len(texts)} licence texts")
    if len(sys.argv) == 3:
        write_cast_notices(root, Path(sys.argv[2]))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
