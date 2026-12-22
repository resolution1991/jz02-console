# JZ02V10 功能模块开发

功能模块与管理台编译为同一个 Go 程序。每个模块有一个入口和独立配置文件，进入页面统一校验管理员会话。模块由源码注册，入口位于 `/modules/<id>`。

## 模块约定

| 内容 | 约定 |
| --- | --- |
| ID | 稳定的英文小写 ID，如 `host-note`。首字母小写，只用小写字母、数字及连字符，最长 48 字符。 |
| 标签页 | 可在 `Tabs []ModuleTab` 中注册稳定的 `Key` 和面向操作者的 `Title`。管理台使用这些值生成目录入口和登录返回地址，模块以 `?tab=<key>` 读取页签。键名规则与模块 ID 相同。 |
| GET | 显示当前配置与状态。使用 `html/template` 转义动态数据，GET 只读。 |
| POST | 读取表单体中的字段，逐项验证，保存后用 303 返回模块页面。管理台统一校验 HTTPS、会话与同源，默认限制请求体为 16 KiB。较大的表单可指定 `MaxPostBytes`。设置 `Reauthenticate` 的写操作会校验表单字段 `current_password`。 |
| 数据 | 小型配置使用 `ModuleSettings[T]`，保存在 systemd 的状态目录下的 `modules/<id>.json`，文件权限 0600。读写有大小上限，写入用原子替换。 |
| 样式 | 使用 `/assets/style.css` 以及原生 HTML 表单和表格。静态资源随二进制嵌入。 |
| 权限 | 模块在无登录管理台账户下运行。涉及设备的系统级修改，应新增专用接口、定义允许的字段并独立验证。 |

## 实现一个配置模块

在项目根目录新建 `module_host_note.go`。以下示例保存一条本机备注，放到源码即可随管理台构建。

```go
package main

import (
    "errors"
    "html/template"
    "net/http"
    "os"
    "strings"
    "unicode/utf8"
)

type hostNoteSettings struct {
    Note string `json:"note"`
}

const hostNotePath = "/modules/host-note"

var hostNotePage = template.Must(template.New("host-note").Parse(
    `<!doctype html><html lang="zh-CN"><meta charset="utf-8">
    <meta name="viewport" content="width=device-width,initial-scale=1">
    <title>主机备注</title><link rel="stylesheet" href="/assets/style.css">
    <link rel="stylesheet" href="/assets/modules.css">
    <main class="example-workspace"><a class="guide-back" href="/modules">‹ 返回功能模块</a>
    <h1>主机备注</h1><form class="example-form data-panel" method="post" action="/modules/host-note">
    <label for="note">备注内容</label><input id="note" name="note" value="{{.}}" maxlength="120">
    <button class="primary-button" type="submit">保存备注</button></form></main></html>`))

func init() {
    // Debian systemd 为管理台设置 STATE_DIRECTORY。
    stateDir := os.Getenv("STATE_DIRECTORY")
    if stateDir == "" {
        return
    }
    validate := func(value hostNoteSettings) error {
        if !utf8.ValidString(value.Note) || utf8.RuneCountInString(value.Note) > 120 {
            return errors.New("备注须为 120 个字符以内")
        }
        return nil
    }
    store, err := OpenModuleSettings(stateDir, "host-note",
        func() hostNoteSettings { return hostNoteSettings{} }, validate)
    if err != nil {
        panic(err)
    }
    registeredModules = append(registeredModules, Module{
        ID: "host-note", Title: "主机备注", Description: "为设备保存一条简短备注",
        Get: func(w http.ResponseWriter, r *http.Request) {
            value, err := store.Load()
            if err != nil {
                http.Error(w, "暂时无法读取备注", http.StatusInternalServerError)
                return
            }
            w.Header().Set("Content-Type", "text/html; charset=utf-8")
            _ = hostNotePage.Execute(w, value.Note)
        },
        Post: func(w http.ResponseWriter, r *http.Request) {
            if err := r.ParseForm(); err != nil || len(r.PostForm["note"]) != 1 {
                http.Error(w, "无效的备注表单", http.StatusBadRequest)
                return
            }
            value := hostNoteSettings{Note: strings.TrimSpace(r.PostForm.Get("note"))}
            if err := validate(value); err != nil {
                http.Error(w, err.Error(), http.StatusBadRequest)
                return
            }
            if err := store.Save(value); err != nil {
                http.Error(w, "暂时无法保存备注", http.StatusInternalServerError)
                return
            }
            http.Redirect(w, r, hostNotePath, http.StatusSeeOther)
        },
    })
}
```

## 集成和测试

1. 字段使用明确的 Go 类型和默认值。需要变更存量字段时，先设计对旧 JSON 的迁移，再上线新结构。
2. 本地执行 `go test ./...`，验证匿名访问、登录后读取、合法提交、字段错误和重启后重新读取。会话与同源校验由路由复用，模块测试可通过真实登录覆盖。
3. 用 `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /tmp/jz02-console .` 构建。在设备上替换二进制并重启 `jz02-console.service` 后，通过功能模块页进入。
4. 让采集和写入随请求完成，设置超时，避免后台轮询。读取或写入失败时向管理员返回明确原因，日志只记录操作结果和诊断上下文。

模块配置数据可独立备份。需要读取更大的文件或长期采集数据的业务，应将其运行和存储交给独立的系统服务，管理台只提供配置和状态入口。
