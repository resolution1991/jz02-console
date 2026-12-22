#!/usr/bin/python3
"""Handle one authenticated local proxy configuration operation."""

from datetime import datetime, timezone
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import shutil
import socket
import struct
import subprocess
import tempfile


STATE = Path("/var/lib/jz02-proxy")
PROFILES = STATE / "profiles"
DRAFT = STATE / "draft.json"
ACTIVE = STATE / "active.json"
SAVED = STATE / "subscriptions.json"
ENABLED = STATE / "enabled"
MODE = STATE / "mode.json"
RELAY_UPLINK = Path("/var/lib/jz02-relay/uplink")
RELAY_LAN_POLICY = Path("/var/lib/jz02-relay/current/lan.json")
CORE = "/usr/local/libexec/jz02-mihomo"
CONSOLE = "/usr/local/libexec/jz02-console"
NETWORK = "/usr/local/libexec/jz02-proxy-network.py"
LAN = "/usr/local/libexec/jz02-proxy-lan.py"
CACHE = "/var/cache/jz02-proxy"
UNIT = "jz02-mihomo.service"
LAN_UNIT = "jz02-mihomo-lan.service"
RUN_UNPRIVILEGED = [
    "/usr/bin/setpriv", "--reuid=jz02-proxy", "--regid=jz02-proxy",
    "--clear-groups", "--no-new-privs",
]
SYSTEMCTL = "/usr/bin/systemctl"
ENV = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C.UTF-8",
       "SYSTEMD_PAGER": "cat", "GOMAXPROCS": "2", "GOMEMLIMIT": "48MiB",
       "HOME": "/nonexistent"}
MAX_REQUEST = 16 << 20
MAX_CONFIG = 2 << 20
MAX_META = 192 << 10
MAX_PROFILE = 512 << 10
MAX_SAVED = 8
RULE_PAGE = 24
RULE_BATCH = 768
RULE_BATCH_BYTES = 192 << 10
MAX_REPLY = 512 << 10
MAX_NAME = 96
PYTHON = ["/usr/bin/python3", "-I", "-B"]
REVISION = re.compile(r"[0-9a-f]{64}")


class Rejected(Exception):
    """A message safe to display in the administrator interface."""


def run(args, *, timeout=5, content=None, required=True):
    try:
        result = subprocess.run(
            args, input=content if content is not None else b"",
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            check=False, timeout=timeout, cwd="/", env=ENV,
        )
    except (OSError, subprocess.SubprocessError):
        raise Rejected("代理操作超时或系统服务暂不可用。") from None
    if required and result.returncode:
        raise Rejected("代理系统服务未能完成操作。")
    return result


def sync_dir(folder):
    fd = os.open(folder, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def private_write(path, data, group=None):
    with path.open("xb") as out:
        os.fchmod(out.fileno(), 0o600)
        out.write(data)
        if group is not None:
            os.fchown(out.fileno(), 0, group)
            os.fchmod(out.fileno(), 0o640)
        out.flush()
        os.fsync(out.fileno())


def install_pointer(path, revision):
    if revision is None:
        path.unlink(missing_ok=True)
    else:
        staged = STATE / (".pointer-" + secrets.token_hex(12))
        try:
            staged.symlink_to(f"profiles/{revision}/config.json")
            os.replace(staged, path)
        finally:
            staged.unlink(missing_ok=True)
    sync_dir(STATE)


def profile_pointer(path):
    try:
        target = Path(os.readlink(path))
    except FileNotFoundError:
        return None
    if (len(target.parts) != 3 or target.parts[0] != "profiles"
            or target.parts[2] != "config.json" or not REVISION.fullmatch(target.parts[1])):
        raise Rejected("代理配置索引无效。")
    return target.parts[1]


def profile(path):
    return profile_by_revision(profile_pointer(path))


def profile_by_revision(revision):
    if revision is None:
        return None
    with (PROFILES / revision / "profile.json").open("rb") as handle:
        data = handle.read(MAX_PROFILE + 1)
    if len(data) > MAX_PROFILE:
        raise Rejected("代理配置摘要超出大小限制。")
    result = json.loads(data)
    if result["digest"] != revision:
        raise Rejected("代理配置版本无法核对。")
    return result


def display_name(value):
    return value.get("name") or ("在线订阅" if value["source"] == "url" else "YAML 配置")


def summary(value, *, compact=False):
    if value is None:
        return None
    result = {key: value[key] for key in ("meta", "digest", "updated_at", "source")}
    result.update(name=display_name(value), can_refresh=bool(value.get("url")))
    if compact:
        meta = value["meta"]
        result["meta"] = {key: meta[key] for key in ("nodes", "rule_count", "protocols", "fallback", "dns_mode")
                          if key in meta}
        result["meta"]["group_count"] = len(meta.get("groups") or [])
    return result


def saved_revisions(active):
    try:
        with SAVED.open("rb") as handle:
            revisions = json.loads(handle.read(1025))
    except FileNotFoundError:
        revisions = []
    if (not isinstance(revisions, list) or len(revisions) > MAX_SAVED
            or any(not isinstance(item, str) or not REVISION.fullmatch(item) for item in revisions)
            or len(set(revisions)) != len(revisions)):
        raise Rejected("订阅列表记录无效。")
    if active is None or active["digest"] in revisions:
        return revisions
    # Include the legacy active profile and recover the shelf if publishing was
    # interrupted after switching the active pointer and before saving its entry.
    return [active["digest"], *(item for item in revisions if item != active.get("replaces"))]


def save_revisions(revisions):
    staged = STATE / (".subscriptions-" + secrets.token_hex(12))
    try:
        private_write(staged, json.dumps(revisions, separators=(",", ":")).encode())
        os.replace(staged, SAVED)
        sync_dir(STATE)
    finally:
        staged.unlink(missing_ok=True)


def requested_revision(request):
    revision = request.get("digest")
    if not isinstance(revision, str) or not REVISION.fullmatch(revision):
        raise Rejected("订阅版本无效，请刷新页面。")
    return revision


def current_mode():
    try:
        with MODE.open("rb") as handle:
            saved = json.loads(handle.read(256))
    except FileNotFoundError:
        return "lte"
    if saved.get("mode") not in {"lte", "lan"}:
        raise Rejected("代理网络模式记录无效。")
    return saved["mode"]


def read_status(helper):
    return json.loads(run(PYTHON + [helper, "status"], timeout=8).stdout)


def select_unit(mode):
    return LAN_UNIT if mode == "lan" else UNIT


def relay_uplink():
    try:
        mode = RELAY_UPLINK.read_text(encoding="ascii").strip()
    except FileNotFoundError:
        return ""
    return mode if mode in {"lte", "lan"} else "unknown"


def check_relay_radio(mode, password):
    current = current_mode()
    changing_role = mode != current
    replacing_profile = mode == "lan" and bool(password)
    if not changing_role and not replacing_profile:
        return
    guard = relay_uplink()
    if changing_role and guard and guard != mode:
        frpc = run([SYSTEMCTL, "show", "jz02-frpc.service", "-p", "ActiveState", "--value"]).stdout.strip()
        if frpc not in {b"inactive", b"failed"}:
            raise Rejected("SakuraFrp 正在使用已固定的穿透出口。请先停用网络代理，在「设备联网 → 上网方式」更换出口，再启用代理。")
    if not (replacing_profile or (current == "lan" and mode == "lte")):
        return
    try:
        pin = json.loads(RELAY_LAN_POLICY.read_text(encoding="ascii")).get("pin")
    except FileNotFoundError:
        return
    if not pin:
        return
    # Compare the managed profile UUID: a saved rule or an unrelated Wi-Fi must not block switching.
    ident = run(["/usr/bin/nmcli", "-g", "connection.uuid", "connection", "show", "id", "JZ02-PROXY-LAN"],
                required=False).stdout.decode().strip()
    if ident != pin:
        return
    unit = "jz02-relay-lan.service"
    if run([SYSTEMCTL, "show", unit, "-p", "ActiveState", "--value"]).stdout.strip() not in {b"inactive", b"failed"}:
        raise Rejected("局域网监听正在使用此 Wi-Fi。请先在「服务发布 → 局域网访问」停止监听，再切换。换到新 Wi-Fi 后，须在该页授权并启动监听。")
    if replacing_profile and run([SYSTEMCTL, "is-enabled", "--quiet", unit], required=False).returncode == 0:
        raise Rejected("局域网入口已设为开机监听此 Wi-Fi。请先到「服务发布 → 局域网访问」关闭开机监听。更换 Wi-Fi 后，可在该页重新授权并开启。")


def status():
    mode = current_mode()
    lan = read_status(LAN)
    network = lan if mode == "lan" else read_status(NETWORK)
    active, draft = profile(ACTIVE), profile(DRAFT)
    saved = [summary(profile_by_revision(revision), compact=True) for revision in saved_revisions(active)]
    running = run([SYSTEMCTL, "is-active", "--quiet", select_unit(mode)], required=False).returncode == 0
    return {
        "ok": True, "mode": mode, "relay_uplink": relay_uplink(), "desired_enabled": ENABLED.is_file(), "running": running,
        "ready": bool(network.get("ready")), "wan": bool(network.get("wan")),
        "wlan": bool(network.get("wlan")), "attached": bool(network.get("attached")),
        "lan_ip": lan.get("lan_ip", "") if mode == "lan" else "",
        "lan_prefix": lan.get("lan_prefix", 0) if mode == "lan" else 0,
        "lan_ssid": lan.get("lan_ssid", "") if mode == "lan" else "",
        "saved_ssid": lan.get("saved_ssid", ""), "proxy_port": lan.get("proxy_port", 17890),
        "active": summary(active), "draft": summary(draft), "saved": saved,
        "can_refresh": bool((draft and draft.get("url")) or any(item["can_refresh"] for item in saved)),
    }


def clean_profiles():
    referenced = {*saved_revisions(profile(ACTIVE)), profile_pointer(DRAFT)}
    if not PROFILES.is_dir():
        return
    for path in PROFILES.iterdir():
        if path.name not in referenced and REVISION.fullmatch(path.name) and path.is_dir() and not path.is_symlink():
            shutil.rmtree(path)


def candidate_data(payload):
    # The import worker runs without root and has no access to the private
    # configuration directory. Check the fixed listeners again at this boundary.
    config = payload["config"]
    dns = {"enable": True, "listen": "0.0.0.0:15353", "enhanced-mode": "redir-host",
           "ipv6": False, "nameserver": ["system"]}
    fake_dns = {
        **dns, "enhanced-mode": "fake-ip", "fake-ip-range": "198.18.0.1/16",
        "fake-ip-ttl": 1, "fake-ip-filter-mode": "blacklist",
        "fake-ip-filter": ["localhost", "+.localhost", "+.local", "+.lan", "+.localdomain",
                           "+.home.arpa", "+.in-addr.arpa", "+.ip6.arpa"],
    }
    fields = {
        "mode": "rule", "interface-name": "wwan0", "ipv6": False,
        "log-level": "silent", "find-process-mode": "off",
        "geo-auto-update": False, "geodata-loader": "memconservative",
        "profile": {"store-selected": False, "store-fake-ip": False},
        "listeners": [{"name": "jz02-tproxy", "type": "tproxy", "listen": "127.0.0.1",
                       "port": 17895, "udp": True}],
    }
    extra = {"proxies", "proxy-groups", "rules", "proxy-providers", "rule-providers"}
    if (not isinstance(config, dict) or not config.keys() <= fields.keys() | extra | {"dns"}
            or any(config.get(key) != value for key, value in fields.items())
            or config.get("dns") not in (dns, fake_dns)
            or not isinstance(config.get("rules"), list) or not config["rules"]):
        raise Rejected("生成的配置未通过固定监听或路由策略检查。")
    for kind in ("proxy-providers", "rule-providers"):
        for item in config.get(kind, {}).values():
            if item.get("type") != "inline" or {"url", "path"} & item.keys():
                raise Rejected("代理集合尚未固化，不能应用。")
    data = json.dumps(config, ensure_ascii=False, separators=(",", ":")).encode()
    if len(data) > MAX_CONFIG:
        raise Rejected("生成的配置超过运行大小限制。")
    return data


def prepare(worker_input):
    encoded = json.dumps(worker_input, ensure_ascii=False).encode()
    result = run(RUN_UNPRIVILEGED + [CONSOLE, "-prepare-proxy-import"], content=encoded, timeout=39)
    if len(result.stdout) > MAX_REQUEST:
        raise Rejected("生成的代理配置超过运行大小限制。")
    payload = json.loads(result.stdout)
    if "error" in payload:
        message = payload["error"]
        raise Rejected(message if isinstance(message, str) and len(message) <= 240 else "导入未完成。")
    return payload


def stage(request, *, replaces=None):
    name = request.get("name", "")
    if not isinstance(name, str) or len(name.encode()) > MAX_NAME or (name and not name.isprintable()):
        raise Rejected("订阅名称须为不超过 96 字节的可显示文本。")
    name = name.strip()
    worker_input = {key: value for key, value in request.items() if key in {"yaml", "url", "options"}}
    payload = prepare(worker_input)
    publish_candidate(request, name, payload, replaces)


def publish_candidate(request, name, payload, replaces, *, rule_edit=False):
    data = candidate_data(payload)
    metadata = payload["meta"]
    if len(json.dumps(metadata, ensure_ascii=False).encode()) > MAX_META:
        raise Rejected("草稿摘要超过大小限制。")
    revision = hashlib.sha256(data + secrets.token_bytes(16)).hexdigest()
    gid = pwd.getpwnam("jz02-proxy").pw_gid
    PROFILES.mkdir(mode=0o750, exist_ok=True)
    os.chown(PROFILES, 0, gid)
    PROFILES.chmod(0o750)
    scratch = Path(tempfile.mkdtemp(prefix=".candidate-", dir=PROFILES))
    candidate = PROFILES / revision
    source_url = request.get("url", "")
    published = False
    try:
        os.chown(scratch, 0, gid)
        scratch.chmod(0o750)
        private_write(scratch / "config.json", data, gid)
        record = {
            "digest": revision, "meta": metadata,
            "source": "url" if source_url else "yaml",
            "url": source_url, "options": request["options"],
            "updated_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        }
        record["name"] = name or display_name(record)
        if replaces is not None:
            record["replaces"] = replaces
        if rule_edit:
            record["rule_edit"] = True
        record_bytes = json.dumps(record, ensure_ascii=False).encode()
        if len(record_bytes) > MAX_PROFILE:
            raise Rejected("订阅配置摘要超过大小限制。")
        private_write(scratch / "profile.json", record_bytes)
        tested = run(RUN_UNPRIVILEGED + [CORE, "-t", "-d", CACHE, "-f", str(scratch / "config.json")],
                     timeout=12, required=False)
        if tested.returncode:
            raise Rejected("Mihomo 校验未通过。请检查节点参数、规则及其引用的策略。")
        sync_dir(scratch)
        os.rename(scratch, candidate)
        sync_dir(PROFILES)
        install_pointer(DRAFT, revision)
        published = True
    finally:
        if not published:
            shutil.rmtree(scratch, ignore_errors=True)
            if profile_pointer(DRAFT) != revision:
                shutil.rmtree(candidate, ignore_errors=True)
    clean_profiles()


def stored_routing(revision):
    row = profile_by_revision(revision)
    with (PROFILES / revision / "config.json").open("rb") as handle:
        body = handle.read(MAX_CONFIG + 1)
    if len(body) > MAX_CONFIG:
        raise Rejected("当前配置超出读取限制。")
    config = json.loads(body)
    rules = config.get("rules")
    if not isinstance(rules, list) or not 1 <= len(rules) <= 12000:
        raise Rejected("当前配置的主规则清单无效。")
    meta = row["meta"]
    provider_rows = meta["rule_count"] - len(rules)
    if not 0 <= provider_rows <= 12000 - len(rules):
        raise Rejected("当前配置的规则统计无效。")
    options = row["options"]
    source = meta.get("source_fallback", "")
    if not source and options.get("fallback") in ("", "keep"):
        source = meta.get("fallback", "")
    return row, config, provider_rows, source


def rule_page(request):
    digest = requested_revision(request)
    offset = request.get("offset", 0)
    if type(offset) is not int or not 0 <= offset < 12000 or offset % RULE_PAGE:
        raise Rejected("规则页码无效。")
    if digest not in (profile_pointer(ACTIVE), profile_pointer(DRAFT)):
        raise Rejected("配置版本已变化，请刷新页面。")
    row, config, provider_rows, source = stored_routing(digest)
    rules = config["rules"]
    if offset >= len(rules):
        raise Rejected("该页超出当前规则数量。")
    # A browser page contains 24 rows. Read many pages from this immutable
    # revision at once; align every block to page boundaries. Quoted strings
    # can expand in JSON, so bound encoded bytes as well as row count.
    chunk = []
    size = 0
    for start in range(offset, min(len(rules), offset + RULE_BATCH), RULE_PAGE):
        group = rules[start:start + RULE_PAGE]
        cost = len(json.dumps(group, ensure_ascii=False).encode("utf-8"))
        if size + cost > RULE_BATCH_BYTES:
            if not chunk:
                raise Rejected("该页规则文本过大，无法读取。")
            break
        size += cost
        chunk.extend(group)
    page = {"rules": chunk, "offset": offset, "total": len(rules),
            "provider_rows": provider_rows, "source_fallback": source}
    if offset == 0:
        page["fallback"] = row["options"].get("fallback") or "keep"
        page["extra_rules"] = row["options"]["extra_rules"]
    return {"ok": True, "rule_page": page}


def stage_routing(request):
    digest = requested_revision(request)
    if profile_pointer(ACTIVE) != digest:
        raise Rejected("当前生效配置已变化，请刷新页面后再编辑。")
    if profile_pointer(DRAFT):
        raise Rejected("已有待应用草稿，请先应用或丢弃，再修改分流。")
    changes = request.get("options")
    if not isinstance(changes, dict) or set(changes) != {"fallback", "extra_rules", "preferred_node"}:
        raise Rejected("分流编辑字段无效。")
    extra = changes["extra_rules"]
    if (not isinstance(extra, str) or len(extra.encode()) > (32 << 10)
            or changes["fallback"] not in ("keep", "direct", "proxy") or changes["preferred_node"] != ""):
        raise Rejected("分流编辑字段无效或超出大小限制。")
    row, config, provider_rows, source = stored_routing(digest)
    options = {**row["options"], "fallback": changes["fallback"], "extra_rules": extra}
    if options["fallback"] == (row["options"].get("fallback") or "keep") and extra == row["options"]["extra_rules"]:
        raise Rejected("分流设置尚未更改。")
    result = prepare({"options": options, "routing": {
        "rules": config["rules"], "old_extra": row["options"]["extra_rules"],
        "source_fallback": source, "provider_rows": provider_rows,
        "has_proxy_group": "JZ02-代理" in row["meta"]["groups"],
    }})
    rules = result.get("rules")
    if (not isinstance(rules, list) or not 1 <= len(rules) <= 12000 - provider_rows
            or not all(isinstance(rule, str) for rule in rules) or not isinstance(result.get("fallback"), str)):
        raise Rejected("规则草稿校验失败。")
    config["rules"] = rules
    meta = {**row["meta"], "rule_count": len(rules) + provider_rows,
            "fallback": result["fallback"], "source_fallback": source}
    # Keep the subscription source and its override settings for future manual
    # refreshes. The existing config and its running core are untouched here.
    publish_candidate({"url": row.get("url", ""), "options": options}, display_name(row),
                      {"config": config, "meta": meta}, digest, rule_edit=True)


def stop_core():
    run([SYSTEMCTL, "stop", UNIT, LAN_UNIT], timeout=23)
    for helper in (NETWORK, LAN):
        if read_status(helper).get("attached"):
            run(PYTHON + [helper, "detach"], timeout=12)


def start_or_wait(restart=False):
    mode = current_mode()
    network = read_status(LAN if mode == "lan" else NETWORK)
    if not network.get("ready"):
        stop_core()
        return
    verb = "restart" if restart else "start"
    result = run([SYSTEMCTL, verb, select_unit(mode)], timeout=40, required=False)
    observed = status()
    if not observed["ready"]:
        stop_core()
    elif result.returncode or not (observed["running"] and observed["attached"]):
        raise Rejected("Mihomo 未能接入所选网络，请检查配置和当前联网状态。")


def disable():
    ENABLED.unlink(missing_ok=True)
    sync_dir(STATE)
    stop_core()


def switch_mode(request):
    mode = request.get("mode")
    ssid = request.get("ssid", "")
    password = request.get("wifi_password", "")
    if not isinstance(mode, str) or mode not in {"lte", "lan"} or not all(
        isinstance(value, str) for value in (ssid, password)
    ) or len(ssid.encode()) > 32 or len(password.encode()) > 64:
        raise Rejected("代理模式或无线连接字段无效。")
    payload = {"mode": mode} if mode == "lte" else {"mode": mode, "ssid": ssid, "wifi_password": password}
    check_relay_radio(mode, password)
    was_enabled = ENABLED.is_file()
    stop_core()
    try:
        result = run(PYTHON + [LAN, "switch"], content=json.dumps(payload, ensure_ascii=False).encode(),
                     timeout=60, required=False)
        reply = json.loads(result.stdout)
        if result.returncode or not reply.get("ok"):
            error = reply.get("error")
            raise Rejected(error if isinstance(error, str) and len(error) <= 240 else "无法切换无线网络。")
        if current_mode() != mode:
            raise Rejected("新的无线网络模式未通过确认。")
    except (OSError, Rejected, ValueError, KeyError):
        if was_enabled:
            try:
                start_or_wait()
            except (OSError, Rejected, ValueError, KeyError):
                disable()
                raise Rejected("无线网络切换后代理未恢复，已停止代理。请通过 USB 检查网络。") from None
        raise
    if was_enabled:
        try:
            start_or_wait()
        except (OSError, Rejected, ValueError, KeyError):
            disable()
            raise Rejected("无线网络已切换。代理未能在新模式启动，已暂停代理。") from None


def switch_profile(revision, old, saved, updated):
    # Keep a legacy active profile searchable once it stops being the active
    # pointer. Publishing the new index is deferred until the core accepts it.
    save_revisions(saved)
    if old == revision:
        if updated != saved:
            save_revisions(updated)
        return
    install_pointer(ACTIVE, revision)
    try:
        if ENABLED.is_file():
            start_or_wait(restart=True)
        if updated != saved:
            save_revisions(updated)
    except (OSError, Rejected, ValueError, KeyError):
        install_pointer(ACTIVE, old)
        try:
            if ENABLED.is_file() and old:
                start_or_wait(restart=True)
            elif ENABLED.is_file():
                disable()
        except (OSError, Rejected, ValueError, KeyError):
            disable()
            raise Rejected("新配置未启动，已恢复旧配置并停用代理。") from None
        raise Rejected("新配置未启动，已恢复原配置。") from None


def inherit_selections(source, destination):
    # The active group may have changed since preparing this rule-only draft.
    # Copy while holding the same broker lock as node selection and apply.
    target = PROFILES / destination / "selected.json"
    try:
        with (PROFILES / source / "selected.json").open("rb") as handle:
            choices = handle.read((64 << 10) + 1)
    except FileNotFoundError:
        target.unlink(missing_ok=True)
        return
    if len(choices) > (64 << 10):
        raise Rejected("已保存的节点选择超出限制。")
    staged = target.with_name(".selection-" + secrets.token_hex(12))
    try:
        private_write(staged, choices)
        os.replace(staged, target)
        sync_dir(target.parent)
    finally:
        staged.unlink(missing_ok=True)


def apply(request):
    revision = requested_revision(request)
    draft = profile(DRAFT)
    if not draft or revision != draft["digest"]:
        raise Rejected("草稿版本已变化，请刷新页面后重新确认。")
    active = profile(ACTIVE)
    saved = saved_revisions(active)
    updated = [revision, *(item for item in saved if item not in (revision, draft.get("replaces")))]
    if len(updated) > MAX_SAVED:
        raise Rejected("最多可保存 8 份订阅，请先删除一份其他订阅，再应用草稿。")
    if draft.get("rule_edit"):
        if "expected_active" not in request and (not active or active["digest"] != draft["replaces"]):
            raise Rejected("当前生效配置已变化，请刷新页面后重新确认要替换的配置。")
        inherit_selections(draft["replaces"], revision)
    switch_profile(revision, active["digest"] if active else None, saved, updated)
    install_pointer(DRAFT, None)
    clean_profiles()


def activate(request):
    revision = requested_revision(request)
    active = profile(ACTIVE)
    saved = saved_revisions(active)
    if revision not in saved:
        raise Rejected("找不到要切换的订阅，请刷新页面。")
    switch_profile(revision, active["digest"] if active else None, saved, saved)


def delete(request):
    revision = requested_revision(request)
    active = profile(ACTIVE)
    saved = saved_revisions(active)
    if revision not in saved:
        raise Rejected("找不到要删除的订阅，请刷新页面。")
    removing_active = bool(active and active["digest"] == revision)
    if removing_active and ENABLED.is_file():
        raise Rejected("请先停用代理，再删除正在使用的订阅。")
    draft = profile(DRAFT)
    if draft and draft.get("replaces") == revision:
        raise Rejected("这份订阅有待应用的更新，请先应用或丢弃草稿。")
    save_revisions([item for item in saved if item != revision])
    if removing_active:
        install_pointer(ACTIVE, None)
    clean_profiles()


def discard(request):
    revision = requested_revision(request)
    if profile_pointer(DRAFT) != revision:
        raise Rejected("草稿版本已变化，请刷新页面后重新确认。")
    install_pointer(DRAFT, None)
    clean_profiles()


def refresh(request):
    active, draft = profile(ACTIVE), profile(DRAFT)
    saved = saved_revisions(active)
    if "digest" in request:
        revision = requested_revision(request)
        if draft and draft["digest"] == revision:
            selected = draft
        elif revision in saved:
            selected = profile_by_revision(revision)
        else:
            raise Rejected("找不到要更新的订阅，请刷新页面。")
    else:
        selected = next((value for value in (draft, active) if value and value.get("url")), None)
        if selected is None:
            selected = next((value for value in map(profile_by_revision, saved) if value.get("url")), None)
    if not selected or not selected.get("url"):
        raise Rejected("当前没有可更新的订阅地址。")
    revision = selected["digest"]
    replaces = revision if revision in saved else selected.get("replaces")
    stage({"url": selected["url"], "name": display_name(selected), "options": selected["options"]}, replaces=replaces)


def enable():
    if profile_pointer(ACTIVE) is None:
        raise Rejected("请先导入并应用一份配置。")
    if not ENABLED.is_file():
        private_write(ENABLED, b"")
        sync_dir(STATE)
    try:
        start_or_wait()
    except (OSError, Rejected, ValueError, KeyError):
        disable()
        raise Rejected("未能启用代理。设备已停止代理转发。") from None


def runtime_request(op, request):
    filename = "jz02-proxy-runtime.py" if Path(__file__).name.startswith("jz02-") else "proxy_runtime.py"
    spec = importlib.util.spec_from_file_location("jz02_proxy_runtime", Path(__file__).with_name(filename))
    runtime = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(runtime)
    revision = profile_pointer(ACTIVE)
    if "digest" in request and requested_revision(request) != revision:
        raise Rejected("当前配置已切换，请重新打开节点页。")
    path = PROFILES / revision / "config.json" if revision else None
    mode = current_mode()
    try:
        if op == "inventory":
            return runtime.nodes(mode, path, request.get("group"))
        if op == "delay":
            return runtime.delay(mode, path, request.get("names"))
        return runtime.select(mode, path, request.get("group"), request.get("node"))
    except runtime.Rejected as exc:
        raise Rejected(str(exc)) from None


def dispatch(request):
    if not isinstance(request, dict) or not isinstance(request.get("op"), str):
        raise Rejected("无效的代理设置请求。")
    op = request["op"]
    valid = {
        "status": {"op"}, "rules": {"op", "digest", "offset"}, "edit-rules": {"op", "digest", "options"}, "stage": {"op", "yaml", "url", "options", "name", "expected_draft"},
        "refresh": {"op", "digest", "expected_draft"}, "apply": {"op", "digest", "expected_active"},
        "activate": {"op", "digest", "expected_active"}, "delete": {"op", "digest"}, "discard": {"op", "digest"},
        "enable": {"op"}, "disable": {"op"},
        "mode": {"op", "mode", "ssid", "wifi_password"},
        "inventory": {"op", "group", "digest"}, "delay": {"op", "names", "digest"},
        "select": {"op", "group", "node", "digest"},
    }
    if op not in valid or not request.keys() <= valid[op]:
        raise Rejected("未知的代理设置操作。")
    if op == "status":
        return status()
    if op == "rules":
        return rule_page(request)
    if op in {"inventory", "delay"}:
        return runtime_request(op, request)
    with (STATE / ".lock").open("ab") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Rejected("正在处理另一项代理设置，请稍后重试。") from None
        if op in {"apply", "activate"} and "expected_active" in request:
            if request["expected_active"] != (profile_pointer(ACTIVE) or ""):
                raise Rejected("当前生效配置已变化，请刷新页面后重新确认要替换的配置。")
        if op in {"stage", "refresh"} and "expected_draft" in request:
            if request["expected_draft"] != (profile_pointer(DRAFT) or ""):
                raise Rejected("待应用草稿已经变化，请刷新页面后重新确认。")
        if op == "stage":
            options = request.get("options")
            if (not isinstance(options, dict) or options.keys() != {"fallback", "preferred_node", "extra_rules"}
                    or not all(isinstance(v, str) for v in options.values())
                    or any(not isinstance(request.get(k, ""), str) for k in ("url", "yaml"))):
                raise Rejected("导入表单格式无效。")
            if (len(request.get("url", "").encode()) > 4096
                    or len(request.get("yaml", "").encode()) > MAX_CONFIG
                    or len(options["extra_rules"].encode()) > (32 << 10)):
                raise Rejected("代理配置输入超过体积限制。")
            stage(request)
        elif op == "edit-rules":
            stage_routing(request)
        elif op == "refresh":
            refresh(request)
        elif op == "apply":
            apply(request)
        elif op == "activate":
            activate(request)
        elif op == "delete":
            delete(request)
        elif op == "discard":
            discard(request)
        elif op == "enable":
            enable()
        elif op == "disable":
            disable()
        elif op == "mode":
            switch_mode(request)
        elif op == "select":
            return runtime_request(op, request)
        return {"ok": True}


def object_pairs(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise Rejected("代理请求包含重复字段。")
    return result


def main():
    with socket.socket(fileno=0) as conn:
        try:
            _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
            if uid != pwd.getpwnam("jz02-console").pw_uid:
                return
            conn.settimeout(5)
            with conn.makefile("rb") as incoming:
                line = incoming.readline(MAX_REQUEST + 1)
            if len(line) > MAX_REQUEST or not line.endswith(b"\n"):
                raise Rejected("代理请求超出体积限制。")
            result = dispatch(json.loads(line, object_pairs_hook=object_pairs))
        except Rejected as exc:
            result = {"ok": False, "error": str(exc)}
        except (OSError, ValueError, KeyError, AttributeError, TypeError):
            result = {"ok": False, "error": "代理配置或运行状态暂不可用。"}
        try:
            encoded = json.dumps(result, ensure_ascii=False).encode() + b"\n"
            if len(encoded) > MAX_REPLY:
                encoded = b'{"ok":false,"error":"Response size limit exceeded."}\n'
            conn.sendall(encoded)
        except OSError:
            pass


if __name__ == "__main__":
    main()
