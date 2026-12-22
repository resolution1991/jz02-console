# JZ02V10 设备部署

适用于已配置 NetworkManager 和 systemd 的 Debian 13 ARM64 设备。以下命令从仓库根目录执行，安装步骤使用目标设备的 root 会话。先备份已有配置、服务单元和程序，并保留 USB 恢复通道。

## 构建与部署

```sh
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /tmp/jz02-console .
```

部署使用 [jz02-console.service](../deploy/jz02-console.service) 以及 `deploy/` 下的系统配置 socket、模板和恢复单元。Go 程序位于 `/usr/local/libexec/jz02-console`，系统配置程序为 `/usr/local/libexec/jz02-config-broker.py`。管理台使用专用的无登录系统账号运行。

```sh
adduser --system --group --no-create-home --home /nonexistent --shell /usr/sbin/nologin jz02-console
```

将构建出的程序复制到设备的临时工作目录，保留同级 `deploy/` 目录。在该目录执行以下命令。热点配置服务预期连接名为 `WIFI`，配置文件为 `/etc/NetworkManager/system-connections/WIFI.nmconnection`。先核对现有设备布局。

```sh
install -D -m 0755 jz02-console /usr/local/libexec/jz02-console
install -m 0755 deploy/config_broker.py /usr/local/libexec/jz02-config-broker.py
install -m 0644 deploy/jz02-console.service deploy/jz02-config.socket \
  deploy/jz02-config@.service deploy/jz02-config-recover.service /etc/systemd/system/
```

新部署时将下面的文件放在仅 root 可访问的 `/etc/jz02-console/` 中。

| 文件 | 内容 |
| --- | --- |
| `setup-token` | 随机 32 字节的无填充 Base64URL, 只向初始化操作者提供 |
| `listen` | 每行一个带 8443 端口的 IPv4 监听地址，包含 `127.0.0.1`、热点网关和 `192.168.68.1` |
| `ca.crt`、`ca.key` | 用于该设备的 CA 证书和签名私钥，仅系统配置进程读取签名私钥 |
| `server.crt`、`server.key` | 当前管理地址的 HTTPS 证书及私钥。证书 SAN 包含回环、Wi-Fi 与 RNDIS 地址。 |

监听文件示例为每行一个 `127.0.0.1:8443` 形式的地址。只写设备实际使用的地址。为每台设备单独签发证书，在客户端核对并信任对应 CA。将上述证书、私钥及监听文件放好后再启用服务。私钥和令牌由 root 持有，权限设为 0600。管理台通过 systemd 的 LoadCredential 读取所需文件。

生成初始化令牌时把输出重定向到受保护的文件，或在设备的 root 会话执行以下命令。

```sh
install -d -m 0700 /etc/jz02-console
(umask 077; set -C; python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > /etc/jz02-console/setup-token)
systemctl daemon-reload
systemctl enable --now jz02-config.socket jz02-console.service
systemctl enable jz02-config-recover.service
```

管理员由初始化页面写入 `/var/lib/jz02-console/admin.json`。升级现有布局时可更换二进制后重启管理台。

## 首次访问与检查

```sh
systemctl is-active jz02-console.service jz02-config.socket
journalctl -u jz02-console.service -n 30 --no-pager
curl --cacert /etc/jz02-console/ca.crt https://127.0.0.1:8443/setup -o /dev/null -w '%{http_code}\n'
```

首次访问应能打开初始化页面。按监听文件中的地址访问，例如热点网关 `https://192.168.69.1:8443/`。有 ADB 授权的终端也可执行 `adb -s "$ANDROID_SERIAL" forward --no-rebind tcp:18443 tcp:8443`，访问 `https://127.0.0.1:18443/`。完成后用 `adb -s "$ANDROID_SERIAL" forward --remove tcp:18443` 撤销转发。

使用初始化令牌创建唯一管理员。重启后再次登录，确认账号持久化。重启会清空内存会话。现有账号迁移逻辑见 [store.go](../store.go)，升级前请先核对旧单元的参数和状态路径。

## 可选组件与回退

按[功能手册](features.md)选择组件。基础单元会尝试拉起 `jz02-proxy.socket`，未安装代理时检查日志并区分可选单元缺失与管理台启动失败。单独安装管理台不会安装 Docker、Mihomo 或 frpc。

如果升级后无法访问，先通过 USB 检查日志、监听地址、证书和凭据路径。停止受影响的服务，恢复同一版本的程序、配置与单元，执行 `systemctl daemon-reload` 并重新启动原服务。保留管理员状态文件，避免重新初始化。逐项验证登录、网络出口和已启用的模块。
