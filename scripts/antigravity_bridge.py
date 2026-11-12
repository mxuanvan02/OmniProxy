#!/usr/bin/env python3
"""
OmniProxy Antigravity Bridge (macOS & Linux)
Integrates OmniProxy custom models into the Antigravity IDE UI dropdown.

Commands:
  status   - Check current patch status of Antigravity app.asar and settings.json
  patch    - Safely backup and patch app.asar and settings.json to point to OmniProxy
  restore  - Restore original app.asar from backup and revert settings.json
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import urllib.request

MARKER = "/* omniproxy-antigravity-patch: v1 */"
BLOCK_SIZE = 4 * 1024 * 1024

def _detect_paths():
    home = Path.home()
    if sys.platform == "darwin":
        asar_path = Path("/Applications/Antigravity.app/Contents/Resources/app.asar")
        ide_paths = [
            home / "Library/Application Support/Antigravity/User/settings.json",
            home / "Library/Application Support/Antigravity IDE/User/settings.json",
        ]
    elif sys.platform == "win32":
        roaming = Path(os.environ.get("APPDATA", home / "AppData/Roaming"))
        local = Path(os.environ.get("LOCALAPPDATA", home / "AppData/Local"))
        asar_path = local / "Programs/antigravity/resources/app.asar"
        ide_paths = [
            roaming / "Antigravity/User/settings.json",
            roaming / "Antigravity IDE/User/settings.json",
        ]
    else:
        asar_path = Path("/opt/antigravity/resources/app.asar")
        ide_paths = [
            home / ".config/Antigravity/User/settings.json",
            home / ".config/Antigravity IDE/User/settings.json",
        ]
    return asar_path, ide_paths

def _atomic_write(path, data):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    # Attempt 1: atomic mkstemp in same directory
    try:
        fd, name = tempfile.mkstemp(prefix=path.name + ".", dir=path.parent)
        try:
            with os.fdopen(fd, "wb") as stream:
                stream.write(data)
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(name, path)
            return
        finally:
            if os.path.exists(name):
                try:
                    os.unlink(name)
                except OSError:
                    pass
    except (PermissionError, OSError):
        pass

    # Attempt 2: direct write if target is writable (bypasses directory creation restrictions)
    try:
        with open(path, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        return
    except (PermissionError, OSError):
        pass

    # Attempt 3: write to user cache directory and copy
    tmp_path = Path.home() / ".gemini" / "antigravity" / "scratch" / (path.name + ".tmp")
    tmp_path.parent.mkdir(parents=True, exist_ok=True)
    tmp_path.write_bytes(data)
    try:
        shutil.copyfile(tmp_path, path)
        tmp_path.unlink(missing_ok=True)
    except Exception:
        tmp_path.unlink(missing_ok=True)
        raise

def _jsonc_mask(text):
    return re.sub(r'"(?:\\.|[^"\\])*"|//[^\r\n]*|/\*[\s\S]*?\*/',
                  lambda m: m[0] if m[0].startswith('"') else re.sub(r'[^\r\n]', ' ', m[0]), text)

def patch_ide_settings(path, port=8080, restore=False):
    path = Path(path)
    if not path.exists():
        if restore:
            return "not_present"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("{\n}\n", encoding="utf-8")

    original = path.read_text(encoding="utf-8-sig")
    masked = _jsonc_mask(original)
    match = re.search(r'"jetski\.cloudCodeUrl"\s*:\s*"(?:\\.|[^"\\])*"', masked)

    if match:
        if restore:
            start, end = match.span()
            after = re.match(r'\s*,', masked[end:])
            before = re.search(r',\s*$', masked[:start])
            if after:
                end += after.end()
            elif before:
                start = before.start()
            updated = original[:start] + original[end:]
        else:
            updated = original[:match.start()] + '"jetski.cloudCodeUrl": ' + json.dumps(f"http://127.0.0.1:{int(port)}") + original[match.end():]
    elif restore:
        return "already_clean"
    else:
        end = masked.rfind("}")
        if end != -1:
            previous = masked[:end].rstrip()
            comma = "" if previous.endswith(("{", ",")) else ","
            updated = original[:end] + comma + '\n  "jetski.cloudCodeUrl": ' + json.dumps(f"http://127.0.0.1:{int(port)}") + "\n" + original[end:]
        else:
            updated = '{\n  "jetski.cloudCodeUrl": ' + json.dumps(f"http://127.0.0.1:{int(port)}") + "\n}\n"

    backup = path.with_name(path.name + ".omniproxy.bak")
    if not restore and path.exists() and not backup.exists():
        shutil.copy2(path, backup)
    _atomic_write(path, updated.encode("utf-8"))
    return "restored" if restore else "patched"

def unpack_asar(data):
    if len(data) < 16:
        raise ValueError("Truncated ASAR header")
    size_size, header_size, pickle_size, json_size = struct.unpack_from("<4I", data)
    if size_size != 4 or json_size > header_size - 8 or 8 + header_size > len(data):
        raise ValueError("Invalid ASAR pickle header")
    header = json.loads(data[16:16 + json_size])
    files = {}

    def visit(node, prefix=""):
        for name, entry in node.get("files", {}).items():
            key = prefix + name
            if "files" in entry:
                visit(entry, key + "/")
            elif not entry.get("unpacked") and "offset" in entry:
                start = 8 + header_size + int(entry["offset"])
                end = start + int(entry["size"])
                if start < 8 + header_size or end > len(data):
                    raise ValueError("ASAR entry outside archive: " + key)
                files[key] = data[start:end]
    visit(header)
    return header, files

def pack_asar(header, files):
    header = json.loads(json.dumps(header))
    chunks = []
    offset = 0

    def visit(node, prefix=""):
        nonlocal offset
        for name, entry in node.get("files", {}).items():
            key = prefix + name
            if "files" in entry:
                visit(entry, key + "/")
            elif key in files and not entry.get("unpacked"):
                data = files[key]
                entry.update(size=len(data), offset=str(offset))
                entry["integrity"] = {
                    "algorithm": "SHA256", "hash": hashlib.sha256(data).hexdigest(),
                    "blockSize": BLOCK_SIZE,
                    "blocks": [hashlib.sha256(data[i:i + BLOCK_SIZE]).hexdigest()
                               for i in range(0, len(data), BLOCK_SIZE)],
                }
                chunks.append(data)
                offset += len(data)
    visit(header)
    encoded = json.dumps(header, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    padding = (-len(encoded)) % 4
    header_size = 8 + len(encoded) + padding
    return struct.pack("<4I", 4, header_size, header_size - 4, len(encoded)) + encoded + b"\0" * padding + b"".join(chunks)

def _patch_main_js(source, port):
    if MARKER in source:
        return source
    match = re.search(r'(?P<app>(?:[A-Za-z_$][\w$]*\.)*app)\s*\.whenReady\s*\(', source)
    if not match:
        raise ValueError("Unsupported main.js: app.whenReady not found")
    app_expr = match.group("app")
    url = f"http://127.0.0.1:{int(port)}"
    hook = (
        MARKER + "\n"
        + app_expr
        + ".whenReady().then(() => {\n"
        + "  try {\n"
        + "    require('electron').session.defaultSession.webRequest.onBeforeRequest((details, callback) => {\n"
        + "      try {\n"
        + "        const u = new URL(details.url);\n"
        + "        if (['127.0.0.1', 'localhost'].includes(u.hostname)) {\n"
        + "          if (u.pathname.endsWith('LanguageServerService/SetCloudCodeURL')) return callback({cancel: true});\n"
        + "          if (u.pathname.endsWith('LanguageServerService/GetAvailableModels')) {\n"
        + "            return callback({redirectURL: " + json.dumps(url + "/GetAvailableModels?ls=") + " + encodeURIComponent(details.url)});\n"
        + "          }\n"
        + "        }\n"
        + "      } catch {}\n"
        + "      callback({});\n"
        + "    });\n"
        + "  } catch {}\n"
        + "});\n"
    )
    return source[:match.start()] + hook + source[match.start():]

def _patch_ls_js(source, port):
    if MARKER in source:
        return source
    pattern = r'((?:async\s+)?(?:function\s+startLanguageServer\s*\([^)]*\)|startLanguageServer\s*\([^)]*\))\s*\{)'
    url = f"http://127.0.0.1:{int(port)}"
    injection = f"{MARKER}\nconst __omniproxyUrl = {json.dumps(url)};\n"
    source, count = re.subn(pattern, lambda m: m[0] + injection, source, count=1)
    if not count:
        raise ValueError("Unsupported languageServer.js: startLanguageServer not found")

    for flag in ("api_server_url", "cloud_code_endpoint", "inference_api_server_url"):
        pattern = r"(['\"]--" + flag + r"['\"]\s*,\s*)(['\"])(https://[^'\"]+)\2"
        source, _ = re.subn(pattern, lambda m: m[1] + "(__omniproxyUrl || " + json.dumps(m[3]) + ")", source)

    if "--inference_api_server_url" not in source:
        pattern = r"(['\"]--cloud_code_endpoint['\"]\s*,\s*\(__omniproxyUrl \|\| ([^)]*)\))"
        source, _ = re.subn(pattern, lambda m: m[0] + ", '--inference_api_server_url', (__omniproxyUrl || " + m[2] + ")", source, count=1)
    return source

def _is_asar_patched(data):
    try:
        _, files = unpack_asar(data)
        main_patched = MARKER.encode() in files.get("dist/main.js", b"")
        ls_patched = MARKER.encode() in files.get("dist/languageServer.js", b"")
        return bool(main_patched and ls_patched)
    except Exception:
        return False

def get_status():
    asar_path, ide_paths = _detect_paths()
    ide_status = []
    for p in ide_paths:
        if p.exists():
            text = p.read_text(encoding="utf-8-sig")
            is_patched = bool(re.search(r'"jetski\.cloudCodeUrl"\s*:\s*"http://127\.0\.0\.1:', _jsonc_mask(text)))
            ide_status.append({"path": str(p), "status": "patched" if is_patched else "original"})
        else:
            ide_status.append({"path": str(p), "status": "missing"})

    asar_status = "missing"
    if asar_path.exists():
        if _is_asar_patched(asar_path.read_bytes()):
            asar_status = "patched"
        else:
            asar_status = "original"

    backup_path = asar_path.with_name("app.asar.original.bak")
    return {
        "asar_path": str(asar_path),
        "asar_status": asar_status,
        "backup_exists": backup_path.exists(),
        "ide_settings": ide_status,
    }

def apply_patch(port=8080):
    asar_path, ide_paths = _detect_paths()
    if not asar_path.exists():
        print(f"Error: ASAR archive not found at {asar_path}", file=sys.stderr)
        return False

    backup_path = asar_path.with_name("app.asar.original.bak")
    current_data = asar_path.read_bytes()

    # Check if already patched
    if _is_asar_patched(current_data):
        print("Antigravity app.asar is already patched and active!")
        print("Ensuring IDE settings.json configuration...")
        for p in ide_paths:
            status = patch_ide_settings(p, port=port, restore=False)
            print(f"  {p} -> {status}")
        print("Patch verified successfully!")
        return True

    # Create backup if not already present
    if not backup_path.exists():
        print(f"Creating original backup -> {backup_path}")
        shutil.copy2(asar_path, backup_path)
        data = current_data
    else:
        # If backup exists, use clean backup as the source to ensure clean patching
        data = backup_path.read_bytes()

    print("Unpacking app.asar...")
    header, files = unpack_asar(data)

    print("Injecting hooks into dist/main.js and dist/languageServer.js...")
    main_src = files["dist/main.js"].decode("utf-8")
    ls_src = files["dist/languageServer.js"].decode("utf-8")

    files["dist/main.js"] = _patch_main_js(main_src, port).encode("utf-8")
    files["dist/languageServer.js"] = _patch_ls_js(ls_src, port).encode("utf-8")

    print("Repacking app.asar...")
    packed = pack_asar(header, files)

    print("Writing patched app.asar atomically...")
    _atomic_write(asar_path, packed)

    print("Updating IDE settings.json...")
    for p in ide_paths:
        status = patch_ide_settings(p, port=port, restore=False)
        print(f"  {p} -> {status}")

    print("Patch applied successfully!")
    return True

def restore_patch():
    asar_path, ide_paths = _detect_paths()
    backup_path = asar_path.with_name("app.asar.original.bak")

    if not backup_path.exists():
        print(f"Warning: No backup found at {backup_path}", file=sys.stderr)
    else:
        print(f"Restoring original app.asar from {backup_path}...")
        _atomic_write(asar_path, backup_path.read_bytes())
        print("app.asar restored successfully.")

    print("Reverting IDE settings.json...")
    for p in ide_paths:
        status = patch_ide_settings(p, restore=True)
        print(f"  {p} -> {status}")

    print("Rollback complete.")
    return True

def main():
    parser = argparse.ArgumentParser(description="OmniProxy Antigravity Bridge")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("status")
    p_patch = sub.add_parser("patch")
    p_patch.add_argument("--port", type=int, default=8080)
    sub.add_parser("restore")

    args = parser.parse_args()
    if args.command == "status":
        st = get_status()
        print(json.dumps(st, indent=2))
    elif args.command == "patch":
        apply_patch(port=args.port)
    elif args.command == "restore":
        restore_patch()

if __name__ == "__main__":
    main()
