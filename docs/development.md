# 开发指南

## 环境与首次运行

使用 macOS 或 Linux，准备 Go 1.24+、Python 3.10+、OpenSSL、Make 和支持 C11 的编译器。前端使用 Go 模板和原生 JavaScript，直接随 Go 程序构建。请从仓库根目录执行命令。

```sh
go mod download
go mod verify
./tools/dev-console.sh
```

在本机访问 `https://127.0.0.1:18443/setup`，按[首次预览说明](../README.md)创建临时账户。端口占用时请先检查是否有 ADB 转发。每次重启脚本都会生成新证书和新令牌。页面或内嵌文档修改后需重新构建。脚本会在终端显示临时令牌，请勿把输出上传到问题单或 CI 日志。

## 请求如何到达设备

1. [main.go](../main.go) 解析监听地址，加载证书与管理员状态，组装路由和内嵌资源。[auth.go](../auth.go) 处理凭据与会话，[store.go](../store.go) 负责管理员状态文件。
2. 普通页面由 Go 处理器向 [ui/](../ui/) 模板提供数据。[snapshot.go](../snapshot.go) 采集系统读数，[sample_cache.go](../sample_cache.go) 在短时间内复用结果。修改状态后要使对应缓存失效。
3. 设备操作通过 Unix 套接字交给 [deploy/](../deploy/) 中的专用服务。例如 Docker 页面由 [docker_module.go](../docker_module.go) 发起请求，经 `jz02-docker.socket` 和 `jz02-docker@.service` 交给 [docker_broker.py](../deploy/docker_broker.py)。排错时按页面、套接字、单元日志、底层引擎的顺序检查。
4. [自动指示程序](../cmd/jz02-indicators/) 根据设备状态和事件选择灯效。[事件目录](../internal/indicator/catalog.go) 定义允许的事件，[灯控程序](../led/) 管理优先级、计时与硬件写入。详见[灯效与事件接口](灯效与事件接口.md)。

## 扩展模块

按[模块开发示例](module-development.md)创建模块并注册 ID 和页签。该文档也嵌入管理台，修改示例后同时检查在线指南和 Markdown 下载。

- 读取操作放在 GET，写入走 POST。沿用统一的会话、同源和请求体限制。敏感操作配置再次认证，成功后用 303 跳转。
- 服务端验证字段、操作类型和长度。特权服务需独立复核请求，限定可执行操作。避免向浏览器返回订阅凭据、完整命令行或原始异常。
- 对新增入口测试未登录跳转、合法请求、非法输入、后端不可用和重复提交。修改导航时覆盖窄屏菜单、返回地址和页签。新增资源类型时同步检查嵌入规则及静态路由。

## 本地回归

```sh
gofmt -l .
go vet ./...
go test -count=1 ./...
go test -race ./...
python3 -B -m unittest discover -s deploy
make -C led test OUT=../bin
```

`gofmt -l` 应无输出。竞态检测在支持的主机平台运行，需要启用 cgo。Python 命令执行 unittest 用例，C 测试检查渲染与状态切换。两者都不验证真实硬件。定位单个问题可用 `go test -v -run TestDefaultIPv4Route .` 或 `python3 -B -m unittest discover -s deploy -p 'test_config_broker.py' -v`。

## 构建与验收

```sh
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/jz02-console .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/jz02-indicators ./cmd/jz02-indicators
file bin/jz02-console bin/jz02-indicators
```

两个文件均应为 Linux ARM64 ELF。灯控程序可在 ARM64 Linux 上执行 `make -C led OUT=../bin`。macOS 交叉构建依赖见 [build-macos.sh](../led/build-macos.sh)。

| 变更范围 | 补充验证 |
| --- | --- |
| 登录与状态文件 | 用隔离状态目录检查错误令牌、初始化、退出、重启后登录和旧会话失效 |
| 网络、转发或代理 | 在可恢复的 Linux 测试环境检查网络命名空间、入口限制、断线恢复和规则撤销，参阅[转发验证](单隧道多服务转发.md) |
| RGB 与事件 | 核对板型，在测试设备验证覆盖顺序、到期恢复与服务停止后的亮度，参阅[自动指示规则](自动指示规则.md) |

网络命名空间脚本、独立 OpenSSH 集成脚本与真机检查需单独执行。部分脚本会改变网络规则或灯光，先确认运行环境和恢复步骤。部署及回退见[设备部署](deployment.md)。

## 提交改动

从 main 创建分支，每次提交聚焦一个问题。提交前执行 `git diff --cached --check`，逐项检查暂存文件。拉取请求请写清问题、改动、实测平台、执行结果和未验证部分。新增依赖时同步提交 go.mod 与 go.sum，涉及单元或状态格式变更时补充升级及回退步骤。
