package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const dockerModulePath = "/modules/docker"
const dockerCSRF = "jz02-docker-csrf-v1"

var dockerTabs = []ModuleTab{
	{Key: "containers", Title: "容器"}, {Key: "images", Title: "镜像"}, {Key: "volumes", Title: "数据卷"},
}
var dockerContainerID = regexp.MustCompile("^[0-9a-f]{64}$")
var dockerImageID = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var dockerName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$")
var dockerPage = template.Must(template.New("docker.html").Funcs(template.FuncMap{
	"dockerBytes": dockerBytes, "dockerDate": func(seconds int64) string {
		if seconds <= 0 {
			return "—"
		}
		return time.Unix(seconds, 0).Local().Format("2006-01-02 15:04")
	}, "dockerCPU": func(percent *float64) string {
		if percent == nil {
			return "—"
		}
		return fmt.Sprintf("%.1f%%", *percent)
	}, "dockerShortID": func(id string) string {
		short := strings.TrimPrefix(id, "sha256:")
		if len(short) > 12 {
			return short[:12]
		}
		return short
	},
}).ParseFS(ui, "ui/docker.html", "ui/shell.html"))

func dockerBytes(n int64) string {
	switch {
	case n < 0:
		return "—"
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	}
}

type dockerEngine struct {
	Version       string `json:"version"`
	APIVersion    string `json:"api_version"`
	StorageDriver string `json:"storage_driver"`
	CgroupVersion string `json:"cgroup_version"`
	Architecture  string `json:"architecture"`
	MemoryBytes   int64  `json:"memory_bytes"`
	CPUs          int    `json:"cpus"`
}
type dockerPort struct {
	IP            string `json:"ip"`
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
	Protocol      string `json:"protocol"`
}
type dockerContainer struct {
	ID     string       `json:"id"`
	Name   string       `json:"name"`
	Image  string       `json:"image"`
	State  string       `json:"state"`
	Status string       `json:"status"`
	Ports  []dockerPort `json:"ports"`
}
type dockerImage struct {
	ID        string   `json:"id"`
	Tags      []string `json:"tags"`
	SizeBytes int64    `json:"size_bytes"`
	Created   int64    `json:"created"`
	InUse     bool     `json:"in_use"`
}
type dockerVolume struct {
	Name   string `json:"name"`
	Driver string `json:"driver"`
}
type dockerStats struct {
	Available        bool     `json:"available"`
	MemoryBytes      int64    `json:"memory_bytes"`
	MemoryLimitBytes int64    `json:"memory_limit_bytes"`
	CPUPercent       *float64 `json:"cpu_percent"`
	PIDs             int      `json:"pids"`
}
type dockerDetail struct {
	dockerContainer
	Addresses        []string    `json:"addresses"`
	Health           string      `json:"health"`
	Created          string      `json:"created"`
	StartedAt        string      `json:"started_at"`
	FinishedAt       string      `json:"finished_at"`
	RestartCount     int         `json:"restart_count"`
	ExitCode         int         `json:"exit_code"`
	MemoryLimitBytes int64       `json:"memory_limit_bytes"`
	Stats            dockerStats `json:"stats"`
}
type dockerState struct {
	OK         bool              `json:"ok"`
	Error      string            `json:"error"`
	Engine     dockerEngine      `json:"engine"`
	Containers []dockerContainer `json:"containers"`
	Images     []dockerImage     `json:"images"`
	Volumes    []dockerVolume    `json:"volumes"`
	Detail     dockerDetail      `json:"detail"`
	Logs       string            `json:"logs"`
	CreatedID  string            `json:"created_id"`
}
type dockerRequest struct {
	Action        string `json:"action"`
	Tab           string `json:"tab,omitempty"`
	ID            string `json:"id,omitempty"`
	Name          string `json:"name,omitempty"`
	Command       string `json:"command,omitempty"`
	Reference     string `json:"reference,omitempty"`
	MemoryMB      int    `json:"memory_mb,omitempty"`
	HostPort      int    `json:"host_port,omitempty"`
	ContainerPort int    `json:"container_port,omitempty"`
}
type dockerView struct {
	State                              dockerState
	Tab, View, ID, CSRF, Notice, Error string
}

func (dockerView) Navigation() SiteNavigation {
	return moduleNavigation("docker")
}
func (dockerView) Tabs() []ModuleTab { return dockerTabs }

type dockerModule struct{ socket string }

func newDockerModule(socket string) Module {
	m := dockerModule{socket: socket}
	return Module{ID: "docker", Title: "Docker", Description: "查看容器、镜像和数据卷，管理容器运行状态及日志。", Tabs: dockerTabs, Get: m.get, Post: m.post}
}
func init() { registeredModules = append(registeredModules, newDockerModule("/run/jz02-docker.sock")) }

func (m dockerModule) call(ctx context.Context, req dockerRequest) (dockerState, error) {
	const limit = 512 << 10
	var state dockerState
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", m.socket)
	if err != nil {
		return state, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	timeout := 20 * time.Second
	if req.Action == "pull" {
		timeout = 135 * time.Second
	}
	if err = conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return state, err
	}
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return state, err
	}
	b, err := bufio.NewReader(io.LimitReader(conn, limit+1)).ReadBytes('\n')
	if len(b) > limit {
		return state, errors.New("Docker broker reply too large")
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(b, &state)
	return state, err
}

var dockerNotices = map[string]string{
	"run": "容器已创建并启动。", "start": "容器已启动。", "stop": "容器已停止。", "restart": "容器已重启。",
	"remove": "容器已删除。", "remove-image": "镜像已删除。",
	"pull": "镜像已拉取，可从本地镜像创建容器。",
}

// The same target validation handles direct visits and return from sign-in.
func dockerTarget(q url.Values) (dockerView, bool) {
	v := dockerView{Tab: "containers"}
	for k, values := range q {
		if len(values) != 1 || (k != "tab" && k != "view" && k != "id" && k != "result") {
			return v, false
		}
	}
	if q.Has("tab") {
		v.Tab = q.Get("tab")
		switch v.Tab {
		case "containers", "images", "volumes":
		default:
			return v, false
		}
	}
	if q.Has("id") || q.Has("view") {
		v.ID, v.View = q.Get("id"), q.Get("view")
		if v.Tab != "containers" || !dockerContainerID.MatchString(v.ID) || (v.View != "inspect" && v.View != "logs") {
			return v, false
		}
	}
	v.Notice = dockerNotices[q.Get("result")]
	if q.Get("result") == "load" {
		v.Notice = "镜像归档已导入。"
	}
	return v, true
}

func dockerDestination(q url.Values) (string, bool) {
	v, ok := dockerTarget(q)
	if !ok {
		return "", false
	}
	if v.ID != "" {
		return dockerModulePath + "?id=" + v.ID + "&view=" + v.View, true
	}
	if q.Has("tab") {
		return dockerModulePath + "?tab=" + v.Tab, true
	}
	return dockerModulePath, true
}

func renderDocker(w http.ResponseWriter, r *http.Request, status int, v dockerView) {
	v.CSRF = sessionFormToken(r, dockerCSRF)
	var page bytes.Buffer
	if err := dockerPage.ExecuteTemplate(&page, "docker.html", v); err != nil {
		http.Error(w, "暂时无法显示 Docker 页面。", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}
func dockerSafeError(state dockerState) string {
	// Only the private broker's own user-facing messages reach this field.
	if state.Error != "" && utf8.ValidString(state.Error) && utf8.RuneCountInString(state.Error) <= 160 && strings.IndexFunc(state.Error, unicode.IsControl) < 0 {
		return state.Error
	}
	return "Docker 操作未完成，请刷新状态后重试。"
}

func (m dockerModule) get(w http.ResponseWriter, r *http.Request) {
	v, ok := dockerTarget(r.URL.Query())
	if !ok {
		renderDocker(w, r, 400, dockerView{Tab: "containers", Error: "Docker 页面地址无效。"})
		return
	}
	req := dockerRequest{Action: "list", Tab: v.Tab}
	if v.View != "" {
		action := "detail"
		if v.View == "logs" {
			action = "logs"
		}
		req = dockerRequest{Action: action, ID: v.ID}
	}
	state, err := m.call(r.Context(), req)
	status := http.StatusOK
	if err != nil {
		status = http.StatusServiceUnavailable
		v.Error = "暂时无法连接 Docker 管理服务，请稍后刷新。"
	} else if !state.OK {
		status = http.StatusConflict
		v.Error = dockerSafeError(state)
	}
	v.State = state
	renderDocker(w, r, status, v)
}

func dockerNumber(s string) (int, bool) {
	if s == "" {
		return 0, true
	}
	value, err := strconv.ParseUint(s, 10, 16)
	return int(value), err == nil
}
func dockerForm(form url.Values) (dockerRequest, string) {
	req := dockerRequest{Action: form.Get("action"), ID: form.Get("id")}
	if dockerNotices[req.Action] == "" {
		return req, "未识别的 Docker 操作。"
	}
	deleting := req.Action == "remove" || req.Action == "remove-image"
	for field, values := range form {
		if len(values) != 1 {
			return req, "表单包含重复字段，请刷新后重试。"
		}
		switch field {
		case "action", "csrf":
		case "id":
			if req.Action == "pull" {
				return req, "提交字段无效。"
			}
		case "reference":
			if req.Action != "pull" {
				return req, "提交字段无效。"
			}
		case "confirm":
			if !deleting {
				return req, "提交字段无效。"
			}
		case "name", "command", "memory_mb", "host_port", "container_port":
			if req.Action != "run" {
				return req, "提交字段无效。"
			}
		default:
			return req, "提交字段无效。"
		}
	}
	if req.Action == "pull" {
		req.Reference = form.Get("reference")
		if req.Reference == "" || len(req.Reference) > 256 || !utf8.ValidString(req.Reference) ||
			strings.IndexFunc(req.Reference, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return req, "请填写有效的 Docker Hub 镜像名，最多 256 字节。"
		}
		return req, ""
	}
	if deleting && form.Get("confirm") != "1" {
		return req, "请先确认删除。"
	}
	if req.Action == "run" || req.Action == "remove-image" {
		if !dockerImageID.MatchString(req.ID) {
			return req, "请选择有效的本地镜像。"
		}
	} else if !dockerContainerID.MatchString(req.ID) {
		return req, "请选择有效的容器。"
	}
	if req.Action != "run" {
		return req, ""
	}
	req.Name = form.Get("name")
	if !dockerName.MatchString(req.Name) {
		return req, "容器名称须以字母或数字开头，最多 63 个字符，可包含点、下划线和连字符。"
	}
	req.Command = strings.TrimSpace(form.Get("command"))
	if !utf8.ValidString(req.Command) || utf8.RuneCountInString(req.Command) > 1024 || strings.IndexFunc(req.Command, unicode.IsControl) >= 0 {
		return req, "启动命令最多 1024 个字符，须在一行内填写。"
	}
	var memoryOK, hostOK, containerOK bool
	req.MemoryMB, memoryOK = dockerNumber(form.Get("memory_mb"))
	if !memoryOK || req.MemoryMB != 0 && (req.MemoryMB < 6 || req.MemoryMB > 128) {
		return req, "内存限额须在 6 至 128 MiB 之间。"
	}
	req.HostPort, hostOK = dockerNumber(form.Get("host_port"))
	req.ContainerPort, containerOK = dockerNumber(form.Get("container_port"))
	if !hostOK || !containerOK || (req.HostPort == 0) != (req.ContainerPort == 0) || req.HostPort != 0 && req.HostPort < 1024 {
		return req, "请成对填写端口。主机端口为 1024 至 65535，容器端口为 1 至 65535。"
	}
	switch req.HostPort {
	case 5037, 8443, 17890:
		return req, "该主机端口已为设备服务保留。"
	}
	return req, ""
}

func (m dockerModule) post(w http.ResponseWriter, r *http.Request) {
	v := dockerView{Tab: "containers"}
	fail := func(status int, message string) { v.Error = message; renderDocker(w, r, status, v) }
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" {
		fail(http.StatusBadRequest, "表单格式无效。")
		return
	}
	if err = r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(http.StatusRequestEntityTooLarge, "提交内容过大。")
		} else {
			fail(http.StatusBadRequest, "表单格式无效。")
		}
		return
	}
	token := sessionFormToken(r, dockerCSRF)
	if token == "" || len(r.PostForm["csrf"]) != 1 || !hmac.Equal([]byte(token), []byte(r.PostForm.Get("csrf"))) {
		fail(http.StatusForbidden, "页面凭据已失效，请刷新后重试。")
		return
	}
	req, message := dockerForm(r.PostForm)
	if req.Action == "remove-image" || req.Action == "run" || req.Action == "pull" {
		v.Tab = "images"
	}
	if message != "" {
		fail(http.StatusBadRequest, message)
		return
	}
	if req.Action == "pull" {
		// Only registry transfers need longer than the console's normal write timeout.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(140 * time.Second))
	}
	finish := startIndicator(r, "docker-"+req.Action)
	state, err := m.call(r.Context(), req)
	finish(err == nil && state.OK)
	if err != nil {
		if req.Action == "pull" {
			fail(http.StatusServiceUnavailable, "镜像拉取的结果尚未确认。请重新打开镜像列表，检查目标镜像是否已经下载。")
			return
		}
		fail(http.StatusServiceUnavailable, "未收到设备操作结果，请刷新状态后确认。")
		return
	}
	if !state.OK {
		fail(http.StatusConflict, dockerSafeError(state))
		return
	}
	q := url.Values{"result": {req.Action}, "tab": {v.Tab}}
	if req.Action == "run" {
		q.Set("tab", "containers")
		if dockerContainerID.MatchString(state.CreatedID) {
			q.Set("id", state.CreatedID)
			q.Set("view", "inspect")
		}
	}
	http.Redirect(w, r, dockerModulePath+"?"+q.Encode(), http.StatusSeeOther)
}
