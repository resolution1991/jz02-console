# JZ02 Console

为运行 Debian 的 JZ02V10 设备提供中文 Web 管理台。通过手机或电脑查看蜂窝网络和 Wi-Fi 出口，管理热点、系统服务与容器，把设备上的服务开放给指定网络，并用板载 RGB 灯显示连接和任务状态。

[开发指南](docs/development.md) · [设备部署](docs/deployment.md) · [功能手册](docs/features.md) · [模块开发](docs/module-development.md) · [MITNC-1.0 许可证](LICENSE)

## 在本机预览

在 macOS 或 Linux 上准备 Git、Go 1.24 或更高版本、Python 3 和 OpenSSL。首次构建需要下载 Go 模块。

```sh
git clone https://github.com/resolution1991/jz02-console.git
cd jz02-console
go test ./...
./tools/dev-console.sh
```

打开 [本机初始化页](https://127.0.0.1:18443/setup)，核对终端显示的临时自签名证书 SHA-256 指纹，输入同一终端中的令牌，创建测试管理员。使用临时密码，无需将证书加入系统信任库。按 Ctrl+C 退出，临时账号和证书随之删除。

预览适合检查初始化、登录、页面导航与表单。系统读数来自当前主机，设备服务缺失时部分页面会提示不可用。请在没有安装 JZ02 服务的开发机上以普通用户运行，部分模块会查询固定路径的本地套接字。

## 功能与依赖

| 任务 | 管理台入口 | 设备侧依赖 |
| --- | --- | --- |
| 查看出口、资源、接口与服务状态 | 系统概览、网络诊断、系统服务 | Linux、systemd |
| 修改热点、SSH 与 Web 管理员 | 系统配置 | 热点和 SSH 修改需要配置服务，热点由 NetworkManager 管理 |
| 运行 ARM64 容器、导入镜像、查看日志 | Docker | Docker Engine 与 Docker 管理服务 |
| 让同网设备访问指定 TCP 服务 | 服务发布 | 局域网转发组件，可独立使用 |
| 通过公网入口访问多个服务 | 内网穿透、服务发布 | SakuraFrp 客户端、隧道及自管公网网关，见[拓扑与限制](docs/单隧道多服务转发.md) |
| 在蜂窝热点与局域网旁路之间切换 | 网络代理 | Mihomo、Geo 数据及网络配置组件 |
| 预览灯效、显示运行状态 | 指示灯 | [板载 RGB 通道](docs/JZ02V10-RGB指示灯.md)、灯控服务与[自动指示程序](docs/自动指示规则.md) |

## 部署到设备

适配目标为 JZ02V10、Debian 13 ARM64。仓库提供应用源码、管理脚本与 systemd 单元。系统镜像、设备证书、第三方程序和服务账号需自行准备。其他机型请先核对网卡名称、热点配置与 LED 通道。

```sh
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/jz02-console .
```

按[部署指南](docs/deployment.md)准备专用用户、TLS 文件与初始化令牌。管理入口只绑定明确的回环或私网 IPv4 地址。请勿将管理端口作为业务服务转发到公网。更改无线网络前先验证 USB 管理通道。

## 参与开发

提交前按[开发指南](docs/development.md)运行相关测试。报告问题时请说明系统版本、启用的模块、复现步骤和预期结果，删除令牌、订阅地址、无线网络标识和账号信息。文档中的实机记录对应各自标注的历史版本。

本项目中由维护者享有版权的原创内容采用 [MIT + NO CLAUDE（MITNC-1.0）](LICENSE) 许可。维护者不授权 Anthropic 及协议第 2 条定义的其他排除方抓取、训练或以其他方式使用这些内容。第三方代码、字体、数据及其他材料沿用各自的许可。

本次变更前已按 [MIT](LICENSE-MIT) 发布的副本继续享有原授权。Kongtu5i 在本次变更前提交的贡献仍按 MIT 许可。
