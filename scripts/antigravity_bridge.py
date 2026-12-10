#!/usr/bin/env python3
"""
OmniProxy Antigravity Bridge (macOS & Linux)
Integrates OmniProxy custom models into the Antigravity IDE UI dropdown.

Commands:
  status   - Check current patch status of Antigravity app.asar and settings.json
  patch    - Safely backup and patch app.asar and settings.json to point to OmniProxy
  restore  - Restore original app.asar from backup and revert settings.json

Privilege handling (macOS)
--------------------------
Since macOS 13 the App Management protection refuses writes inside any .app
bundle under /Applications, even when the user owns the files: the kernel
answers EPERM for create, for replace and for an in-place open alike. No chmod
and no sudo-less trick avoids it — the earlier "try a cache directory then
shutil.copyfile" fallback failed for exactly this reason. Both writes here go
through `_replace_file`, which attempts a normal atomic write and, only on
EPERM, retries through one `osascript ... with administrator privileges` call
(a single native macOS authorization prompt).

`--json` routes human progress to stderr and prints exactly one JSON object on
stdout, so the Go admin handler can report a precise cause instead of a Python
traceback.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import struct
import subprocess
import sys
import tempfile

MARKER = "/* omniproxy-antigravity-patch: v1 */"
BLOCK_SIZE = 4 * 1024 * 1024

EXIT_OK = 0
EXIT_FAILED = 1
EXIT_NEEDS_PRIVILEGE = 3


class PrivilegeError(RuntimeError):
    """The OS refused a write and no elevation path was available."""


def log(msg, json_mode=False):
    print(msg, file=sys.stderr if json_mode else sys.stdout, flush=True)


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


def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def is_writable(path):
    """Report whether this process may write `path`.

    os.access() is misleading here: TCC denies the write while the mode bits
    still read 0644. Only a real open() surfaces the truth, and a real probe file
    is needed when the target does not exist yet.
    """
    path = Path(path)
    if path.exists():
        try:
            fd = os.open(path, os.O_WRONLY)
            os.close(fd)
            return True
        except OSError:
            return False
    try:
        probe = path.parent / (".omniproxy-probe-%d" % os.getpid())
        with open(probe, "wb") as fh:
            fh.write(b"x")
        probe.unlink()
        return True
    except OSError:
        return False


def _atomic_write(path, data):
    """Write `path` without leaving a partial file. Raises PrivilegeError on EPERM."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)

    # Attempt 1: atomic replace inside the same directory.
    try:
        fd, name = tempfile.mkstemp(prefix=path.name + ".", dir=str(path.parent))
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
    except OSError:
        pass

    # Attempt 2: in-place overwrite of the existing file.
    try:
        with open(path, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        return
    except OSError as exc:
        raise PrivilegeError(str(exc))


def _write_via_finder(path, data):
    """Replace `path` with `data` through Finder (macOS).

    macOS TCC/App Management denies shell writes inside /Applications even for
    root via osascript, and `cp -f` is dangerous there: when the create fails it
    can leave the destination unlinked (this is how app.asar went missing).
    Finder is normally granted App Management, so `duplicate ... with replacing`
    swaps the target safely. Stage the payload under the user home with the
    FINAL filename so the duplicate lands with the correct name.
    """
    if sys.platform != "darwin":
        raise PrivilegeError("Finder write is only implemented for macOS")
    path = Path(path)
    staging = Path.home() / ".gemini" / "antigravity" / "scratch"
    staging.mkdir(parents=True, exist_ok=True)
    tmp = staging / path.name
    tmp.write_bytes(data)

    script = (
        'tell application "Finder"\n'
        '  set src to POSIX file "{src}" as alias\n'
        '  set dst to POSIX file "{dst}" as alias\n'
        '  duplicate src to dst with replacing\n'
        'end tell'
    ).format(src=str(tmp), dst=str(path.parent))
    proc = subprocess.run(["osascript", "-e", script], capture_output=True, text=True)
    try:
        tmp.unlink()
    except OSError:
        pass
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()
        raise PrivilegeError(detail or "Finder refused the copy")


def _write_via_admin(path, data):
    """Copy `data` onto `path` through one osascript elevation prompt (macOS).

    Uses `cp -p` (no -f): the destination is overwritten in place, never
    unlinked first, so a denied write cannot destroy the target file.
    """
    if sys.platform != "darwin":
        raise PrivilegeError("elevated write is only implemented for macOS")

    staging = Path.home() / ".gemini" / "antigravity" / "scratch"
    staging.mkdir(parents=True, exist_ok=True)
    tmp = staging / (Path(path).name + ".omniproxy.new")
    tmp.write_bytes(data)

    shell = "/bin/cp -p {src} {dst} && /bin/chmod 644 {dst}".format(
        src=shlex.quote(str(tmp)), dst=shlex.quote(str(path))
    )
    script = 'do shell script "{}" with administrator privileges'.format(
        shell.replace("\\", "\\\\").replace('"', '\\"')
    )
    proc = subprocess.run(["osascript", "-e", script], capture_output=True, text=True)
    try:
        tmp.unlink()
    except OSError:
        pass
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()
        raise PrivilegeError(detail or "administrator authorization was declined")


def _replace_file(path, data, allow_admin=True):
    """Replace `path` with `data`, escalating once when the OS denies the write.

    Returns "direct", "finder" or "admin". Raises PrivilegeError when all
    routes fail. Finder is preferred over the elevated shell because macOS
    TCC/App Management frequently blocks root shell writes into /Applications
    while still allowing Finder to manage the same file.
    """
    try:
        _atomic_write(path, data)
        return "direct"
    except PrivilegeError as direct_error:
        try:
            _write_via_finder(path, data)
            return "finder"
        except PrivilegeError as finder_error:
            if not allow_admin:
                raise PrivilegeError(
                    "macOS refused the write (%s). Finder attempt: %s. "
                    "Grant 'App Management' to the process running OmniProxy in "
                    "System Settings > Privacy & Security." % (direct_error, finder_error)
                )
            try:
                _write_via_admin(path, data)
                return "admin"
            except PrivilegeError as admin_error:
                raise PrivilegeError(
                    "macOS refused the write (%s). Finder attempt: %s. "
                    "Elevated attempt: %s. "
                    "Grant 'App Management' to the process running OmniProxy in "
                    "System Settings > Privacy & Security, or accept the administrator "
                    "prompt when it appears." % (direct_error, finder_error, admin_error)
                )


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


def _patch_ls_defaults_js(source, port):
    """Repoint the LS endpoint constants at OmniProxy (Antigravity 2.32+).

    2.32 moved `--api_server_url` / `--cloud_code_endpoint` out of
    languageServer.js into this module, which exports two string constants
    consumed by baseLsArgs(). Patching languageServer.js alone leaves those
    constants pointing at Google, so the archive looks patched while the
    language server still talks directly upstream. Rewrite the constants in
    place; do not invent extra CLI flags, an unknown flag can abort LS startup.
    """
    if MARKER in source:
        return source
    url = f"http://127.0.0.1:{int(port)}"
    const_pattern = r"(exports\.LS_(?:API_SERVER_URL|CLOUD_CODE_ENDPOINT)\s*=\s*')(https://[^']+)(')"
    source, count = re.subn(const_pattern, lambda m: m.group(1) + url + m.group(3), source)
    if not count:
        raise ValueError("Unsupported lsDefaults.js: LS endpoint constants not found")
    return MARKER + "\n" + source


def _is_asar_patched(data):
    try:
        _, files = unpack_asar(data)
        main_patched = MARKER.encode() in files.get("dist/main.js", b"")
        ls_patched = MARKER.encode() in files.get("dist/languageServer.js", b"")
        # 2.32+ carries the live endpoint constants in dist/lsDefaults.js. When
        # that module exists it must be patched too, otherwise the archive
        # reports "patched" while LS still calls Google directly.
        if "dist/lsDefaults.js" in files:
            defaults_patched = MARKER.encode() in files["dist/lsDefaults.js"]
            return bool(main_patched and ls_patched and defaults_patched)
        return bool(main_patched and ls_patched)
    except Exception:
        return False


def _asar_app_version(path):
    """Read package.json version out of an archive, for backup provenance."""
    try:
        _, files = unpack_asar(Path(path).read_bytes())
        return json.loads(files.get("package.json", b"{}")).get("version", "")
    except Exception:
        return ""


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
    asar_version = ""
    if asar_path.exists():
        asar_version = _asar_app_version(asar_path)
        asar_status = "patched" if _is_asar_patched(asar_path.read_bytes()) else "original"

    backup_path = asar_path.with_name("app.asar.original.bak")
    backup_version = _asar_app_version(backup_path) if backup_path.exists() else ""

    return {
        "asar_path": str(asar_path),
        "asar_status": asar_status,
        "asar_version": asar_version,
        "asar_writable": is_writable(asar_path) if asar_path.exists() else False,
        "backup_exists": backup_path.exists(),
        "backup_version": backup_version,
        "ide_settings": ide_status,
        "platform": sys.platform,
    }


def apply_patch(port=8080, json_mode=False, allow_admin=True):
    result = {"success": False, "action": "patch", "steps": [], "error": ""}
    asar_path, ide_paths = _detect_paths()
    if not asar_path.exists():
        result["error"] = "ASAR archive not found at %s" % asar_path
        return result

    try:
        current_data = asar_path.read_bytes()

        # Already patched: only make sure settings.json agrees, then report.
        if _is_asar_patched(current_data):
            log("Antigravity app.asar is already patched and active!", json_mode)
            for p in ide_paths:
                status = patch_ide_settings(p, port=port, restore=False)
                result["steps"].append({"path": str(p), "status": status})
                log("  %s -> %s" % (p, status), json_mode)
            result["success"] = True
            result["already_patched"] = True
            return result

        backup_path = asar_path.with_name("app.asar.original.bak")
        if not backup_path.exists():
            log("Creating original backup -> %s" % backup_path, json_mode)
            _replace_file(backup_path, current_data, allow_admin=allow_admin)
            result["steps"].append({"path": str(backup_path), "status": "created"})
            data = current_data
        else:
            # Patch from the pristine backup so a half-patched archive is never
            # the input to a re-patch.
            data = backup_path.read_bytes()

        log("Unpacking app.asar...", json_mode)
        header, files = unpack_asar(data)

        log("Injecting hooks into dist/main.js and dist/languageServer.js...", json_mode)
        main_src = files["dist/main.js"].decode("utf-8")
        ls_src = files["dist/languageServer.js"].decode("utf-8")

        files["dist/main.js"] = _patch_main_js(main_src, port).encode("utf-8")
        files["dist/languageServer.js"] = _patch_ls_js(ls_src, port).encode("utf-8")

        # 2.32+ keeps the endpoint constants in a separate module; patch it when
        # present so the effective LS flags point at OmniProxy.
        if "dist/lsDefaults.js" in files:
            log("Repointing LS endpoint constants in dist/lsDefaults.js...", json_mode)
            defaults_src = files["dist/lsDefaults.js"].decode("utf-8")
            files["dist/lsDefaults.js"] = _patch_ls_defaults_js(defaults_src, port).encode("utf-8")

        log("Repacking app.asar...", json_mode)
        packed = pack_asar(header, files)

        log("Writing patched app.asar...", json_mode)
        how = _replace_file(asar_path, packed, allow_admin=allow_admin)
        result["steps"].append({"path": str(asar_path), "status": "written", "method": how})
        log("  app.asar written (%s)" % how, json_mode)

        log("Updating IDE settings.json...", json_mode)
        for p in ide_paths:
            status = patch_ide_settings(p, port=port, restore=False)
            result["steps"].append({"path": str(p), "status": status})
            log("  %s -> %s" % (p, status), json_mode)

        # Read back: a write that returned success but did not land would
        # otherwise be reported as a successful patch.
        if not _is_asar_patched(asar_path.read_bytes()):
            raise RuntimeError("verification failed: app.asar has no patch marker after write")

        result["success"] = True
        return result
    except PrivilegeError as exc:
        result["needs_privilege"] = True
        result["error"] = str(exc)
        return result
    except Exception as exc:
        result["error"] = "%s: %s" % (type(exc).__name__, exc)
        return result


def restore_patch(json_mode=False, allow_admin=True):
    result = {"success": False, "action": "restore", "steps": [], "error": ""}
    asar_path, ide_paths = _detect_paths()
    backup_path = asar_path.with_name("app.asar.original.bak")

    # Settings first: they live in the user's Library and always succeed, so the
    # IDE stops pointing at a proxy that may be gone even when the bundle itself
    # cannot be rewritten yet.
    log("Reverting IDE settings.json...", json_mode)
    for p in ide_paths:
        try:
            status = patch_ide_settings(p, restore=True)
        except Exception as exc:
            status = "error: %s" % exc
        result["steps"].append({"path": str(p), "status": status})
        log("  %s -> %s" % (p, status), json_mode)
    result["settings_restored"] = True

    if not backup_path.exists():
        result["error"] = "No backup found at %s" % backup_path
        return result

    try:
        log("Restoring original app.asar from %s..." % backup_path, json_mode)
        backup_data = backup_path.read_bytes()
        how = _replace_file(asar_path, backup_data, allow_admin=allow_admin)
        result["steps"].append({"path": str(asar_path), "status": "restored", "method": how})
        log("  app.asar restored (%s)" % how, json_mode)

        # Verify the restored archive is byte-identical to the backup.
        if sha256_bytes(asar_path.read_bytes()) != sha256_bytes(backup_data):
            raise RuntimeError("verification failed: restored app.asar does not match the backup")

        result["success"] = True
        return result
    except PrivilegeError as exc:
        result["needs_privilege"] = True
        result["error"] = str(exc)
        return result
    except Exception as exc:
        result["error"] = "%s: %s" % (type(exc).__name__, exc)
        return result


def main():
    parser = argparse.ArgumentParser(description="OmniProxy Antigravity Bridge")
    parser.add_argument("--json", action="store_true", help="emit one JSON object on stdout")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("status")
    p_patch = sub.add_parser("patch")
    p_patch.add_argument("--port", type=int, default=8080)
    sub.add_parser("restore")

    args = parser.parse_args()
    json_mode = bool(getattr(args, "json", False))
    if json_mode and args.command != "status":
        # Keep stdout clean for the single JSON document.
        pass

    if args.command == "status":
        st = get_status()
        print(json.dumps(st) if json_mode else json.dumps(st, indent=2))
        return EXIT_OK

    if args.command == "patch":
        res = apply_patch(port=args.port, json_mode=json_mode)
    else:
        res = restore_patch(json_mode=json_mode)

    print(json.dumps(res) if json_mode else json.dumps(res, indent=2))
    if res.get("success"):
        return EXIT_OK
    return EXIT_NEEDS_PRIVILEGE if res.get("needs_privilege") else EXIT_FAILED


if __name__ == "__main__":
    sys.exit(main())
