package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const sakuraModulePath = "/modules/sakurafrp"

var sakuraTabs = []ModuleTab{
	{Key: "overview", Title: "运行状态"},
	{Key: "config", Title: "隧道配置"},
	{Key: "logs", Title: "运行日志"},
}
var sakuraPage = template.Must(template.ParseFS(ui, "ui/sakura.html", "ui/shell.html"))
var sakuraTokenPattern = regexp.MustCompile(`^[a-zA-Z0-9]{16,128}$`)
var sakuraIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)

type sakuraRequest struct {
	Action    string `json:"action"`
	Token     string `json:"token,omitempty"`
	TunnelIDs string `json:"tunnel_ids,omitempty"`
}

type sakuraState struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error"`
	Configured bool   `json:"configured"`
	TunnelIDs  string `json:"tunnel_ids"`
	Active     string `json:"active"`
	Enabled    bool   `json:"enabled"`
	Version    string `json:"version"`
	Logs       string `json:"logs"`
}

func (s sakuraState) Busy() bool {
	switch s.Active {
	case "active", "activating", "reloading", "deactivating":
		return true
	}
	return false
}

func (s sakuraState) ActiveLabel() string {
	switch s.Active {
	case "active":
		return "运行中"
	case "activating":
		return "正在启动或重试"
	case "deactivating":
		return "正在停止"
	case "reloading":
		return "正在重载"
	case "failed":
		return "启动失败"
	case "inactive":
		return "已停止"
	default:
		return "状态未知"
	}
}

type sakuraView struct {
	State  sakuraState
	Tab    string
	CSRF   string
	Notice string
	Error  string
}

func (sakuraView) Navigation() SiteNavigation {
	return moduleNavigation("sakura")
}

func (sakuraView) Tabs() []ModuleTab { return sakuraTabs }

type sakuraModule struct{ socket string }

func newSakuraModule(socketPath string) Module {
	m := sakuraModule{socket: socketPath}
	return Module{
		ID: "sakurafrp", Title: "SakuraFrp 穿透", Tabs: sakuraTabs,
		Description: "通过 SakuraFrp 连接已创建的隧道，管理开机启动并查看连接日志。",
		Get:         m.get, Post: m.post,
	}
}

func init() {
	registeredModules = append(registeredModules, newSakuraModule("/run/jz02-frpc.sock"))
}

func (m sakuraModule) call(ctx context.Context, request sakuraRequest) (sakuraState, error) {
	const replyLimit = 128 << 10
	var response sakuraState
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", m.socket)
	if err != nil {
		return response, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetDeadline(time.Now().Add(12 * time.Second)); err != nil {
		return response, err
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return response, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, replyLimit+1)).ReadBytes('\n')
	if err != nil {
		return response, err
	}
	if len(line) > replyLimit {
		return response, errors.New("oversized frpc broker response")
	}
	err = json.Unmarshal(line, &response)
	return response, err
}

var sakuraNotices = map[string]string{
	"clear":   "本机保存的访问密钥和隧道 ID 已清除。",
	"save":    "隧道配置已保存。",
	"start":   "已提交启动请求，请查看运行日志确认隧道是否连接成功。",
	"stop":    "客户端已停止。",
	"enable":  "已开启开机启动。",
	"disable": "已关闭开机启动。",
}

func (m sakuraModule) render(w http.ResponseWriter, r *http.Request, tab string, status int, message string) {
	op := "status"
	switch tab {
	case "logs":
		op = "logs"
	case "config":
	default:
		tab = "overview"
	}
	state, err := m.call(r.Context(), sakuraRequest{Action: op})
	if err != nil || !state.OK {
		state.OK = false
		if message == "" {
			message = "暂时无法读取穿透服务，请稍后刷新，或检查 jz02-frpc.socket 服务。"
		}
		if status == http.StatusOK {
			status = http.StatusServiceUnavailable
		}
	}
	view := sakuraView{State: state, Tab: tab, CSRF: sessionFormToken(r, "jz02-frpc-csrf-v1"), Error: message}
	if message == "" {
		view.Notice = sakuraNotices[r.URL.Query().Get("result")]
	}
	var page bytes.Buffer
	if err := sakuraPage.ExecuteTemplate(&page, "sakura.html", view); err != nil {
		http.Error(w, "暂时无法显示内网穿透页面。", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

func (m sakuraModule) get(w http.ResponseWriter, r *http.Request) {
	m.render(w, r, r.URL.Query().Get("tab"), http.StatusOK, "")
}

func normalizeSakuraIDs(raw string) (string, bool) {
	ids := strings.Split(strings.ReplaceAll(raw, "，", ","), ",")
	if len(ids) > 32 {
		return "", false
	}
	seen := make(map[string]bool, len(ids))
	for i, value := range ids {
		id := strings.TrimSpace(value)
		if !sakuraIDPattern.MatchString(id) || seen[id] {
			return "", false
		}
		ids[i], seen[id] = id, true
	}
	return strings.Join(ids, ","), true
}

func (m sakuraModule) post(w http.ResponseWriter, r *http.Request) {
	tab := "overview"
	fail := func(code int, message string) { m.render(w, r, tab, code, message) }
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		fail(http.StatusBadRequest, "表单格式无效。")
		return
	}
	form := r.PostForm
	csrf := sessionFormToken(r, "jz02-frpc-csrf-v1")
	if len(form["csrf"]) != 1 || csrf == "" || !hmac.Equal([]byte(csrf), []byte(form.Get("csrf"))) {
		fail(http.StatusForbidden, "页面凭据已失效，请刷新后重试。")
		return
	}
	action := form.Get("action")
	if len(form["action"]) != 1 || sakuraNotices[action] == "" {
		fail(http.StatusBadRequest, "未识别的隧道操作。")
		return
	}
	request := sakuraRequest{Action: action}
	if action == "clear" {
		tab = "config"
		if len(form["confirm_clear"]) != 1 || form.Get("confirm_clear") != "1" {
			fail(http.StatusBadRequest, "请确认清除本机配置。")
			return
		}
	}
	if action == "save" {
		tab = "config"
		request.Token = strings.TrimSpace(form.Get("token"))
		if len(form["token"]) != 1 || (request.Token != "" && !sakuraTokenPattern.MatchString(request.Token)) {
			fail(http.StatusBadRequest, "访问密钥应为 16 至 128 位英文字母或数字。")
			return
		}
		var valid bool
		request.TunnelIDs, valid = normalizeSakuraIDs(form.Get("tunnel_ids"))
		if len(form["tunnel_ids"]) != 1 || !valid {
			fail(http.StatusBadRequest, "请填写 1 至 32 个不同的隧道 ID，用逗号分隔。每个 ID 为最多 10 位的正整数。")
			return
		}
	}
	finish := startIndicator(r, "sakura-"+action)
	response, err := m.call(r.Context(), request)
	finish(err == nil && response.OK)
	if err != nil {
		fail(http.StatusServiceUnavailable, "未收到设备操作结果，请刷新确认状态。")
		return
	}
	if !response.OK {
		message := response.Error
		if message == "" {
			message = "操作未完成，请刷新状态后重试。"
		}
		fail(http.StatusConflict, message)
		return
	}
	http.Redirect(w, r, sakuraModulePath+"?tab="+tab+"&result="+action, http.StatusSeeOther)
}
