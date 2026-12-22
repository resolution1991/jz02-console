#!/usr/bin/python3
"""Serve one authenticated local system-settings request."""

import base64
import configparser
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import pwd
import re
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import unicodedata
import uuid

CONFIG = Path("/etc/jz02-console")
PROFILE = Path("/etc/NetworkManager/system-connections/WIFI.nmconnection")
LISTEN = CONFIG / "listen"
CERT = CONFIG / "server.crt"
SSH_ACCOUNT = CONFIG / "managed-ssh-user.json"
WIFI_TRANSACTION = CONFIG / ".wifi-transaction"
PROXY_MODE = Path("/var/lib/jz02-proxy/mode.json")
LOCK = "/run/jz02-config.lock"
NMCLI = "/usr/bin/nmcli"
IP = "/usr/sbin/ip"
PORT = 8443
USB = "192.168.68.1"
PRIVATE_RANGES = tuple(ipaddress.IPv4Network(net) for net in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
SSH_NAME = re.compile(r"[a-z][a-z0-9_-]{0,30}")
ENV = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C.UTF-8", "SYSTEMD_PAGER": "cat"}
MAX_REQUEST = 4096


class Rejected(Exception):
    """An error message suitable for the management UI."""


def run(argv, *, content=b"", timeout=5):
    try:
        result = subprocess.run(
            argv, input=content, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            check=True, timeout=timeout, env=ENV, cwd="/",
        )
        return result.stdout
    except (OSError, subprocess.SubprocessError):
        # Some validation errors from external utilities contain input values.
        raise Rejected("系统命令未完成，请检查设备状态后重试。") from None


def private_file(path, limit=128 * 1024):
    with open(path, "rb", opener=lambda name, flags: os.open(name, flags | os.O_NOFOLLOW)) as source:
        meta = os.fstat(source.fileno())
        if meta.st_uid != 0 or not stat.S_ISREG(meta.st_mode) or meta.st_mode & 0o022:
            raise Rejected("配置文件的权限或类型不符合要求。")
        body = source.read(limit + 1)
        if len(body) > limit:
            raise Rejected("配置文件超出大小限制。")
        return body


def replace_file(path, body):
    fd, staged = tempfile.mkstemp(prefix=".jz02-", dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as target:
            target.write(body)
            target.flush()
            os.fsync(target.fileno())
        os.replace(staged, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(staged).unlink(missing_ok=True)


def wifi_profile(body):
    parser = configparser.ConfigParser(interpolation=None, delimiters=("=",))
    parser.read_string(body.decode("utf-8"))
    if parser["connection"]["id"] != "WIFI":
        raise Rejected("未找到可管理的 WIFI 热点配置。")
    ident = str(uuid.UUID(parser["connection"]["uuid"]))
    wireless = next((section for section in ("wifi", "802-11-wireless") if section in parser), "")
    security = next((section for section in ("wifi-security", "802-11-wireless-security") if section in parser), "")
    if (
        not wireless or not security
        or parser[wireless].get("mode") != "ap"
        or parser[security].get("key-mgmt") != "wpa-psk"
        or parser[security].get("psk-flags", "0") != "0"
        or parser["ipv4"].get("method") != "shared"
        or parser["connection"].get("interface-name", "wlan0") != "wlan0"
    ):
        raise Rejected("当前 WIFI 配置与管理台支持的共享热点模式不一致。")
    return ident


def setting(ident, field):
    return run([NMCLI, "-g", field, "--escape", "no", "connection", "show", "uuid", ident]).decode().rstrip("\r\n")


def listener_rows(gateway):
    return f"127.0.0.1:{PORT}\n{USB}:{PORT}\n{gateway}:{PORT}\n".encode("ascii")


def current_gateway():
    rows = private_file(LISTEN, 4096).decode("ascii").splitlines()
    addresses = [str(ipaddress.IPv4Address(row.removesuffix(f":{PORT}"))) for row in rows]
    if len(rows) != 3 or not all(row.endswith(f":{PORT}") for row in rows):
        raise Rejected("管理台监听配置与安装基线不一致。")
    if len(set(addresses)) != 3 or not {"127.0.0.1", USB} <= set(addresses):
        raise Rejected("管理台监听配置与安装基线不一致。")
    return next(address for address in addresses if address not in {"127.0.0.1", USB})


def validate_gateway(value):
    try:
        addr = ipaddress.IPv4Address(value)
    except ipaddress.AddressValueError:
        raise Rejected("请输入有效的局域网 IPv4 网关地址。") from None
    if not any(addr in net for net in PRIVATE_RANGES) or addr.packed[-1] in (0, 255):
        raise Rejected("网关须为私有 IPv4 网段中的可用主机地址，子网掩码为 /24。")
    network = ipaddress.IPv4Network(f"{addr}/24", strict=False)
    occupied = [ipaddress.IPv4Network(f"{USB}/24", strict=False)]
    for interface in json.loads(run([IP, "-j", "-4", "address", "show"])):
        if interface["ifname"] != "wlan0":
            occupied.extend(
                ipaddress.IPv4Network(f"{info['local']}/{info['prefixlen']}", strict=False)
                for info in interface.get("addr_info", []) if info["family"] == "inet"
            )
    for route in json.loads(run([IP, "-j", "-4", "route", "show", "table", "main"])):
        if route.get("dev") != "wlan0" and route.get("dst") not in (None, "default", "0.0.0.0/0"):
            occupied.append(ipaddress.IPv4Network(route["dst"], strict=False))
    if any(network.overlaps(other) for other in occupied):
        raise Rejected("网关网段与 USB 管理网络或设备现有路由重叠。")
    return str(addr)


def check_wifi_values(ssid, password):
    if not ssid.strip() or len(ssid.encode("utf-8")) > 32 or any(unicodedata.category(c)[0] == "C" for c in ssid):
        raise Rejected("热点名称须为 1 至 32 个 UTF-8 字节，不含控制字符。")
    if password and not (re.fullmatch(r"[\x20-\x7e]{8,63}", password) or re.fullmatch(r"[0-9a-fA-F]{64}", password)):
        raise Rejected("热点密码须为 8 至 63 个可打印 ASCII 字符，或 64 位十六进制密钥。")


def change_keyfile_psk(body, password):
    # GLib keyfile string escapes protect backslashes and leading spaces.
    escaped = password.replace("\\", "\\\\").replace(" ", "\\s").encode("ascii")
    result = []
    in_security = False
    replaced = False
    for line in body.splitlines():
        if line.startswith(b"["):
            if in_security and not replaced:
                result.append(b"psk=" + escaped)
                replaced = True
            in_security = line in {b"[wifi-security]", b"[802-11-wireless-security]"}
        if in_security and line.split(b"=", 1)[0].strip() == b"psk":
            result.append(b"psk=" + escaped)
            replaced = True
        else:
            result.append(line)
    if in_security and not replaced:
        result.append(b"psk=" + escaped)
        replaced = True
    if not replaced:
        raise Rejected("热点配置缺少可管理的密码字段。")
    return b"\n".join(result) + b"\n"


def offline_wifi(body, ident, ssid, password, gateway):
    change = [NMCLI, "--offline", "connection", "modify"]
    edited = run(change + ["802-11-wireless.ssid", ssid, "ipv4.addresses", f"{gateway}/24"], content=body)
    if password:
        edited = change_keyfile_psk(edited, password)
        # Validate the secret as part of a complete NetworkManager keyfile.
        edited = run(change + ["ipv4.method", "shared"], content=edited)
    if wifi_profile(edited) != ident:
        raise Rejected("热点连接标识发生变化，已取消保存。")
    return edited


def certificate_for(gateway):
    ca = CONFIG / "ca.crt"
    ca_key = CONFIG / "ca.key"
    leaf_key = CONFIG / "server.key"
    for path in (ca, ca_key, leaf_key):
        private_file(path)
    with tempfile.TemporaryDirectory(prefix="jz02-tls-", dir=CONFIG) as tmp:
        tmp = Path(tmp)
        csr, leaf, ext = tmp / "server.csr", tmp / "server.crt", tmp / "server.ext"
        ext.write_text(
            "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\n"
            "extendedKeyUsage=serverAuth\nsubjectKeyIdentifier=hash\n"
            "authorityKeyIdentifier=keyid,issuer\n"
            f"subjectAltName=IP:127.0.0.1,IP:{USB},IP:{gateway},DNS:localhost\n",
            encoding="ascii",
        )
        openssl = "/usr/bin/openssl"
        run([openssl, "req", "-new", "-key", leaf_key, "-subj", "/CN=JZ02V10", "-out", csr])
        run([
            openssl, "x509", "-req", "-in", csr, "-CA", ca, "-CAkey", ca_key,
            "-set_serial", hex(int.from_bytes(os.urandom(18), "big") + 1),
            "-days", "365", "-sha256", "-extfile", ext, "-out", leaf,
        ])
        run([openssl, "verify", "-CAfile", ca, "-verify_ip", gateway, leaf])
        return leaf.read_bytes()


def hotspot_active(ident):
    raw = run([NMCLI, "-t", "-f", "UUID,DEVICE", "connection", "show", "--active"])
    return f"{ident}:wlan0".encode() in raw.splitlines()


def activate_hotspot(ident, gateway):
    run([NMCLI, "--wait", "5", "connection", "load", PROFILE], timeout=7)
    run([NMCLI, "--wait", "12", "connection", "up", "uuid", ident, "ifname", "wlan0"], timeout=14)
    addresses = json.loads(run([IP, "-j", "-4", "address", "show", "dev", "wlan0"]))
    if not hotspot_active(ident) or not any(
        info["local"] == gateway and info["prefixlen"] == 24
        for device in addresses for info in device.get("addr_info", [])
    ):
        raise Rejected("热点未恢复为预期地址。")


def schedule_web_restart():
    run([
        "/usr/bin/systemd-run", "--quiet", "--collect",
        f"--unit=jz02-console-reload-{os.getpid()}-{os.urandom(4).hex()}", "--on-active=3s",
        "/usr/bin/systemctl", "restart", "jz02-console.service",
    ])


def begin_wifi_transaction(profile, old_gateway, changed_listener):
    backups = {"profile": profile}
    if changed_listener:
        backups.update(cert=private_file(CERT), listen=private_file(LISTEN))
    body = {
        "gateway": old_gateway,
        "backups": {key: base64.b64encode(value).decode("ascii") for key, value in backups.items()},
    }
    replace_file(WIFI_TRANSACTION, json.dumps(body).encode("ascii"))


def finish_wifi_transaction():
    WIFI_TRANSACTION.unlink()
    directory = os.open(CONFIG, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def restore_wifi_transaction(live):
    try:
        body = json.loads(private_file(WIFI_TRANSACTION, 512 * 1024))
    except FileNotFoundError:
        return
    backups = {key: base64.b64decode(value, validate=True) for key, value in body["backups"].items()}
    profile = backups["profile"]
    ident = wifi_profile(profile)
    gateway = str(ipaddress.IPv4Address(body["gateway"]))
    replace_file(PROFILE, profile)
    changed_listener = "cert" in backups
    if changed_listener:
        replace_file(CERT, backups["cert"])
        replace_file(LISTEN, backups["listen"])
    if live:
        activate_hotspot(ident, gateway)
        if changed_listener:
            schedule_web_restart()
    finish_wifi_transaction()


def update_wifi(req):
    try:
        proxy_mode = json.loads(private_file(PROXY_MODE, 256))
    except FileNotFoundError:
        proxy_mode = {"mode": "lte"}
    if proxy_mode.get("mode") != "lte":
        raise Rejected("设备使用局域网旁路模式。请先切回蜂窝热点模式，再修改热点设置。")
    check_wifi_values(req["ssid"], req["password"])
    gateway = validate_gateway(req["gateway"])
    old_gateway = current_gateway()
    old_profile = private_file(PROFILE)
    ident = wifi_profile(old_profile)
    if not hotspot_active(ident):
        raise Rejected("热点当前未启动，请先为 wlan0 启用 WIFI 热点后再保存。")
    reconnect = {"reconnect_url": f"https://{gateway}:{PORT}/"}
    if gateway == old_gateway and req["ssid"] == setting(ident, "802-11-wireless.ssid") and not req["password"]:
        return reconnect
    new_profile = offline_wifi(old_profile, ident, req["ssid"], req["password"], gateway)
    changed_listener = gateway != old_gateway
    if changed_listener:
        new_cert = certificate_for(gateway)
    begin_wifi_transaction(old_profile, old_gateway, changed_listener)
    try:
        replace_file(PROFILE, new_profile)
        activate_hotspot(ident, gateway)
        if changed_listener:
            replace_file(CERT, new_cert)
            replace_file(LISTEN, listener_rows(gateway))
            schedule_web_restart()
        finish_wifi_transaction()
    except (OSError, Rejected, ValueError):
        try:
            restore_wifi_transaction(live=True)
        except (OSError, Rejected, ValueError, KeyError):
            raise Rejected("热点保存未完成，旧配置的恢复也未通过验证。请从 USB 管理入口检查设备。") from None
        raise Rejected("热点应用失败，原设置已恢复。") from None
    return reconnect


def get_account(username):
    try:
        return pwd.getpwnam(username)
    except KeyError:
        return None


def managed_ssh():
    try:
        record = json.loads(private_file(SSH_ACCOUNT, 1024))
    except FileNotFoundError:
        return None
    username, uid = record["username"], record["uid"]
    account = get_account(username)
    if (
        not SSH_NAME.fullmatch(username) or not account or account.pw_uid != uid
        or account.pw_uid < 1000 or account.pw_shell != "/bin/bash"
    ):
        raise Rejected("SSH 专用账号登记与系统用户不一致，请从 USB 管理入口核查。")
    return account


def ssh_password_enabled(username):
    output = run([
        "/usr/sbin/sshd", "-T", "-C", f"user={username},host=localhost,addr=127.0.0.1",
    ]).splitlines()
    if b"passwordauthentication yes" not in output:
        raise Rejected("当前 SSH 未允许密码登录。")
    methods = next((line.split()[1:] for line in output if line.startswith(b"authenticationmethods ")), [b"any"])
    if b"any" not in methods and b"password" not in methods:
        raise Rejected("当前 SSH 要求额外认证步骤，专用账号无法单独使用密码登录。")
    if username == "root" and b"permitrootlogin yes" not in output:
        raise Rejected("当前 SSH 未允许 root 使用密码登录。")


def set_password(username, password):
    run(["/usr/sbin/chpasswd"], content=f"{username}:{password}\n".encode("utf-8"), timeout=10)


def disable_account(username):
    run(["/usr/sbin/usermod", "--lock", "--expiredate", "1", "--", username], timeout=8)


def update_ssh(req):
    username, password = req["username"], req["password"]
    if not SSH_NAME.fullmatch(username):
        raise Rejected("SSH 用户名须以小写字母开头，可包含小写字母、数字、下划线与连字符，最长 31 位。")
    if (
        not 12 <= len(password.encode("utf-8")) <= 128 or ":" in password
        or any(unicodedata.category(c)[0] == "C" for c in password)
    ):
        raise Rejected("SSH 密码须为 12 至 128 个 UTF-8 字节，不含冒号和控制字符。")
    ssh_password_enabled(username)
    old = managed_ssh()
    if username == "root" or (old and username == old.pw_name):
        set_password(username, password)
        return {}
    home = Path("/home") / username
    if get_account(username) or home.exists() or home.is_symlink():
        raise Rejected("该用户名或家目录已存在，请选择新的专用 SSH 用户名。")
    try:
        previous = private_file(SSH_ACCOUNT, 1024)
    except FileNotFoundError:
        previous = None
    run(["/usr/sbin/useradd", "--no-create-home", "--home-dir", home, "--shell", "/bin/bash", "--user-group", "--", username])
    try:
        new = get_account(username)
        if not new or new.pw_uid < 1000 or set(os.getgrouplist(username, new.pw_gid)) != {new.pw_gid}:
            raise Rejected("无法验证新建的 SSH 专用账号。")
        home.mkdir(mode=0o700)
        os.chown(home, new.pw_uid, new.pw_gid)
        set_password(username, password)
        replace_file(SSH_ACCOUNT, json.dumps({"username": username, "uid": new.pw_uid}).encode())
        if old:
            disable_account(old.pw_name)
    except (OSError, Rejected):
        try:
            disable_account(username)
            if previous is None:
                SSH_ACCOUNT.unlink(missing_ok=True)
            else:
                replace_file(SSH_ACCOUNT, previous)
        except (OSError, Rejected):
            raise Rejected("账号保存未完成，请通过现有 SSH 登录核查专用账号状态。") from None
        raise Rejected("专用账号保存失败，原登录配置已恢复。") from None
    return {}


def status():
    ident = wifi_profile(private_file(PROFILE))
    selected = managed_ssh()
    return {
        "wifi": {"ssid": setting(ident, "802-11-wireless.ssid"), "gateway": current_gateway()},
        "ssh": {"username": selected.pw_name if selected else "root"},
    }


def parse_object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise Rejected("系统配置请求包含重复字段。")
    return result


def receive(connection):
    connection.settimeout(2)
    body = bytearray()
    while b"\n" not in body and len(body) <= MAX_REQUEST:
        chunk = connection.recv(min(1024, MAX_REQUEST + 1 - len(body)))
        if not chunk:
            break
        body.extend(chunk)
    if len(body) > MAX_REQUEST or not body.endswith(b"\n") or body.count(b"\n") != 1:
        raise Rejected("系统配置请求的格式或长度无效。")
    return json.loads(body, object_pairs_hook=parse_object)


def with_lock(operation):
    with os.fdopen(os.open(LOCK, os.O_CREAT | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDWR, 0o600), "rb+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Rejected("另一项配置正在保存，请稍后重试。") from None
        return operation()


def dispatch(req):
    operations = {
        "status": ({"op"}, status),
        "wifi": ({"op", "ssid", "password", "gateway"}, update_wifi),
        "ssh": ({"op", "username", "password"}, update_ssh),
    }
    if not isinstance(req, dict) or any(not isinstance(val, str) for val in req.values()):
        raise Rejected("系统配置字段格式无效。")
    op = req.get("op")
    if op not in operations or req.keys() != operations[op][0]:
        raise Rejected("系统配置请求未通过验证。")
    def apply():
        try:
            restore_wifi_transaction(live=True)
        except (OSError, Rejected, ValueError, KeyError):
            raise Rejected("上一次热点保存未完成，请从 USB 管理入口核查。") from None
        return operations[op][1]() if op == "status" else operations[op][1](req)
    return with_lock(apply)


def main():
    with socket.socket(fileno=0) as connection:
        try:
            _, peer_uid, _ = struct.unpack("3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
            permitted = pwd.getpwnam("jz02-console").pw_uid
            if peer_uid != permitted:
                return
            response = {"ok": True, **dispatch(receive(connection))}
        except Rejected as exc:
            response = {"ok": False, "error": str(exc)}
        except (OSError, UnicodeError, ValueError, KeyError, TypeError, configparser.Error):
            response = {"ok": False, "error": "无法读取设备配置或请求格式无效。"}
        try:
            connection.sendall(json.dumps(response, ensure_ascii=False).encode("utf-8") + b"\n")
        except OSError:
            pass


if __name__ == "__main__":
    if sys.argv[1:] == ["--recover"] and os.geteuid() == 0:
        try:
            with_lock(lambda: restore_wifi_transaction(live=False))
        except (OSError, Rejected, ValueError, KeyError, configparser.Error):
            sys.exit("Wi-Fi configuration recovery failed")
    else:
        main()
