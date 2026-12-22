package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const relayModulePath = "/modules/port-relay"
const relayFormScope = "jz02-relay-form-v1"

var relayTabs = []ModuleTab{
	{Key: "overview", Title: "任务概览"}, {Key: "routes", Title: "服务映射"}, {Key: "lan", Title: "局域网访问"},
	{Key: "setup", Title: "公网访问"}, {Key: "uplink", Title: "上网方式"},
}
var relayPage = template.Must(template.ParseFS(ui, "ui/relay*.html", "ui/shell.html"))
var relayLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

type relayRoute struct {
	Name       string `json:"name"`
	PublicPort int    `json:"public_port"`
	TargetIP   string `json:"target_ip"`
	TargetPort int    `json:"target_port"`
}
type relayConfig struct {
	GatewayHost string       `json:"gateway_host"`
	NodeHost    string       `json:"node_host"`
	NodePort    int          `json:"node_port"`
	PublicKey   string       `json:"public_key"`
	Routes      []relayRoute `json:"routes"`
}
type relayState struct {
	LAN        *relayLANState  `json:"lan"`
	Link       *relayLinkState `json:"link"`
	OK         bool            `json:"ok"`
	Error      string          `json:"error"`
	Configured bool            `json:"configured"`
	Config     relayConfig     `json:"config"`
	HostKey    string          `json:"host_key"`
	Active     string          `json:"active"`
	Enabled    bool            `json:"enabled"`
	Revision   string          `json:"revision"`
}
type relayRequest struct {
	Routes           []relayRoute `json:"routes,omitzero"`
	Mode             string       `json:"mode,omitempty"`
	SSID             string       `json:"ssid,omitempty"`
	WiFiPassword     string       `json:"wifi_password,omitempty"`
	Action           string       `json:"action"`
	Config           *relayConfig `json:"config,omitempty"`
	ConfirmEmpty     bool         `json:"confirm_empty,omitempty"`
	ExpectedRevision *string      `json:"expected_revision,omitempty"`
}
type relayModule struct{ socket, linkSocket, sakuraSocket string }
type relayView struct {
	Tab, CSRF, Error, Notice, ReturnTo string
	State                              relayState
	Sakura                             *sakuraState
	Setup                              relayConfig
	NewRoute                           relayRoute
	EditPort                           int
	EditRoute                          relayRoute
}

func (v relayView) Navigation() SiteNavigation {
	page := "relay"
	if v.Tab == "uplink" {
		page = "uplink"
	}
	return moduleNavigation(page)
}
func (relayView) Tabs() []ModuleTab { return relayTabs }
func (v relayView) RouteFields(saved relayRoute) relayRoute {
	if v.EditPort == saved.PublicPort {
		return v.EditRoute
	}
	return saved
}
func (v relayView) ActiveLabel() string { return (sakuraState{Active: v.State.Active}).ActiveLabel() }
func (v relayView) Busy() bool          { return (sakuraState{Active: v.State.Active}).Busy() }

func newPortRelayModule(socket string) Module {
	m := relayModule{socket: socket, linkSocket: "/run/jz02-relay-link.sock", sakuraSocket: "/run/jz02-frpc.sock"}
	return Module{ID: "port-relay", Title: "服务发布", Description: "管理 TCP 服务映射，通过局域网或 SakuraFrp 公网网关提供访问。", Tabs: relayTabs, Get: m.get, Post: m.post}
}
func init() {
	registeredModules = append(registeredModules, newPortRelayModule("/run/jz02-relay.sock"))
}

func (m relayModule) call(ctx context.Context, req relayRequest) (relayState, error) {
	var state relayState
	socket := m.socket
	timeout := 24 * time.Second
	switch req.Action {
	case "link_status", "link_switch":
		socket = m.linkSocket
		if req.Action == "link_switch" {
			timeout = 85 * time.Second
		}
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return state, err
	}
	defer conn.Close()
	cancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer cancel()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return state, err
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return state, err
	}
	err = json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&state)
	return state, err
}

func validRelayHost(s string) bool {
	if ip, err := netip.ParseAddr(s); err == nil {
		return ip.Is4()
	}
	if s == "" || len(s) > 253 || strings.Trim(s, "0123456789.") == "" {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !relayLabel.MatchString(part) {
			return false
		}
	}
	return true
}

func relayKey(value string) (string, bool) {
	if strings.ContainsAny(value, "\r\n") {
		return "", false
	}
	fields := strings.Fields(value)
	if len(fields) < 2 || fields[0] != "ssh-ed25519" {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(fields[1])
	const edPrefix = "\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"
	if err != nil || len(raw) != len(edPrefix)+32 || !bytes.HasPrefix(raw, []byte(edPrefix)) {
		return "", false
	}
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(raw), true
}

func relayValidPort(p int) bool { return p > 0 && p <= 65535 }
func relayCheck(c relayConfig) error {
	if !validRelayHost(c.GatewayHost) || !validRelayHost(c.NodeHost) || !relayValidPort(c.NodePort) {
		return errors.New("请分别填写网关与 SakuraFrp 节点的域名或 IPv4 地址，并填写有效的节点端口。")
	}
	if _, ok := relayKey(c.PublicKey); !ok {
		return errors.New("请粘贴公网网关生成的 Ed25519 公钥，以 ssh-ed25519 开头。")
	}
	return relayCheckRoutes(c.Routes)
}
func relayCheckRoutes(routes []relayRoute) error {
	if len(routes) < 1 || len(routes) > 32 {
		return errors.New("请保留 1 至 32 条端口映射。")
	}
	seen := make(map[int]bool, len(routes))
	for _, r := range routes {
		if r.Name == "" || utf8.RuneCountInString(r.Name) > 48 || strings.IndexFunc(r.Name, unicode.IsControl) >= 0 {
			return errors.New("服务名称应为 1 至 48 个可见字符。")
		}
		if !relayValidPort(r.PublicPort) || !relayValidPort(r.TargetPort) {
			return errors.New("端口须在 1 至 65535 之间。")
		}
		if seen[r.PublicPort] {
			return errors.New("同一个监听端口只能映射到一个服务。")
		}
		seen[r.PublicPort] = true
		ip, err := netip.ParseAddr(r.TargetIP)
		if err != nil || !ip.Is4() || (!ip.IsPrivate() && !ip.IsLoopback()) {
			return errors.New("目标 IP 需为内网 IPv4 或本机回环地址。")
		}
	}
	return nil
}

func relayTab(k string) string {
	switch k {
	case "setup", "routes", "uplink", "lan":
		return k
	}
	return "overview"
}

func (m relayModule) get(w http.ResponseWriter, r *http.Request) {
	tab := relayTab(r.URL.Query().Get("tab"))
	action := "status"
	if tab == "uplink" && r.URL.Query().Get("file") == "" {
		action = "link_status"
	}
	state, err := m.call(r.Context(), relayRequest{Action: action})
	if err != nil || !state.OK {
		msg := "未能读取本机转发服务，请检查 jz02-relay.socket 后刷新。"
		if action == "link_status" {
			msg = "未能读取网络上联，请检查 jz02-relay-link.socket 后刷新。"
		}
		m.render(w, r, tab, state, http.StatusServiceUnavailable, msg)
		return
	}
	if file := r.URL.Query().Get("file"); file != "" {
		filename, content, err := relayExport(file, state)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		io.WriteString(w, content)
		return
	}
	m.render(w, r, relayTab(r.URL.Query().Get("tab")), state, http.StatusOK, "")
}

var relayMessages = map[string]string{
	"map_add": "已添加服务映射。", "map_edit": "已更新服务映射。", "map_remove": "已删除服务映射。",
	"lan_add": "已添加映射。公网网关如已部署，请更新入口 SSH 配置。", "lan_edit": "已更新映射。公网网关如已部署，请更新入口 SSH 配置。", "lan_remove": "已移除映射。公网网关如已部署，请更新入口 SSH 配置。", "lan_clear": "已清理局域网设置。", "lan_start": "已提交启动请求，请查看监听状态。", "lan_stop": "局域网转发已停止。", "lan_enable": "已开启局域网转发的开机启动。", "lan_disable": "已关闭局域网转发的开机启动。", "link_switch": "上联设置已应用，请核对实际出口。", "setup": "网关设置已保存。请将最新配置部署到公网网关。", "add": "已添加映射。请同步公网网关的 SSH 配置。", "edit": "已更新映射。请同步公网网关的 SSH 配置。", "remove": "已删除映射。请同步公网网关的 SSH 配置。", "start": "已提交本机转发服务启动请求。", "stop": "已停止本机转发服务。", "enable": "已开启本机转发服务的开机启动。", "disable": "已关闭本机转发服务的开机启动。", "clear": "已清除本机转发配置。"}

func (m relayModule) render(w http.ResponseWriter, r *http.Request, tab string, state relayState, status int, msg string) {
	v := relayView{Tab: tab, State: state, CSRF: sessionFormToken(r, relayFormScope), Error: msg}
	v.ReturnTo = relayReturnTo(r.URL.Query().Get("next"))
	if r.Method == http.MethodPost {
		v.ReturnTo = relayReturnTo(r.PostForm.Get("next"))
	}
	v.Setup = state.Config
	if tab == "routes" && r.Method == http.MethodGet && r.URL.Query().Get("src") == "docker" {
		if draft, ok := dockerRouteDraft(r.URL.Query()); ok {
			v.NewRoute = draft
		}
	}
	if r.Method == http.MethodGet || state.OK {
		m.readDependencies(r.Context(), &v)
	}
	if status == http.StatusBadRequest && state.OK && r.Method == http.MethodPost {
		v.restoreFields(r.PostForm)
	}
	if msg == "" {
		v.Notice = relayMessages[r.URL.Query().Get("result")]
	}
	var page bytes.Buffer
	if err := relayPage.ExecuteTemplate(&page, "relay.html", v); err != nil {
		http.Error(w, "暂时无法显示服务发布页面。", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

// Restore editable values on validation errors, keeping the separately displayed
// active configuration (including its revision and row identities) untouched.
func (v *relayView) restoreFields(form url.Values) {
	safeText := func(key string) string {
		s := strings.TrimSpace(form.Get(key))
		if strings.Contains(strings.ToUpper(s), "PRIVATE KEY") || strings.Contains(s, "b3BlbnNzaC1rZXkt") {
			return ""
		}
		return s
	}
	route := relayFormRoute(form)
	route.Name = safeText("name")
	route.TargetIP = safeText("target_ip")
	switch strings.TrimPrefix(strings.TrimPrefix(form.Get("action"), "lan_"), "map_") {
	case "setup":
		v.Setup.GatewayHost = safeText("gateway_host")
		v.Setup.NodeHost = safeText("node_host")
		v.Setup.NodePort = relayFormPort(form, "node_port")
		v.Setup.PublicKey, _ = relayKey(safeText("public_key"))
		v.NewRoute = route
	case "add":
		v.NewRoute = route
	case "edit":
		v.EditPort = relayFormPort(form, "original_port")
		v.EditRoute = route
	}
}

func relayFormPort(f url.Values, key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(f.Get(key)))
	if err != nil {
		return 0
	}
	return n
}
func relayFormRoute(f url.Values) relayRoute {
	return relayRoute{Name: strings.TrimSpace(f.Get("name")), PublicPort: relayFormPort(f, "public_port"), TargetIP: strings.TrimSpace(f.Get("target_ip")), TargetPort: relayFormPort(f, "target_port")}
}
func relayUpdate(action string, f url.Values, state relayState) (relayConfig, error) {
	c := state.Config
	switch action {
	case "setup":
		c.GatewayHost = strings.ToLower(strings.TrimSpace(f.Get("gateway_host")))
		c.NodeHost = strings.ToLower(strings.TrimSpace(f.Get("node_host")))
		c.NodePort = relayFormPort(f, "node_port")
		key, ok := relayKey(strings.TrimSpace(f.Get("public_key")))
		if !ok {
			return c, errors.New("请粘贴有效的 Ed25519 公钥。")
		}
		c.PublicKey = key
		if !state.Configured {
			if state.LAN != nil && len(state.LAN.Routes) > 0 {
				c.Routes = state.LAN.Routes
			} else {
				c.Routes = []relayRoute{relayFormRoute(f)}
			}
		}
	default:
		var err error
		c.Routes, err = relayUpdateRoutes(action, f, c.Routes)
		if err != nil {
			return c, err
		}
	}
	return c, relayCheck(c)
}

func relayUpdateRoutes(action string, f url.Values, saved []relayRoute) ([]relayRoute, error) {
	routes := slices.Clone(saved)
	switch action {
	case "add":
		routes = append(routes, relayFormRoute(f))
	case "edit", "remove":
		port := relayFormPort(f, "original_port")
		i := slices.IndexFunc(routes, func(route relayRoute) bool { return route.PublicPort == port })
		if i < 0 {
			return nil, errors.New("此端口映射已改变，请刷新后重试。")
		}
		if action == "remove" {
			routes = slices.Delete(routes, i, i+1)
		} else {
			routes[i] = relayFormRoute(f)
		}
	}
	return routes, relayCheckRoutes(routes)
}

func (m relayModule) post(w http.ResponseWriter, r *http.Request) {
	var current relayState
	tab := "overview"
	fail := func(code int, msg string) { m.render(w, r, tab, current, code, msg) }
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		fail(400, "表单格式无效。")
		return
	}
	f := r.PostForm
	for _, values := range f {
		if len(values) != 1 {
			fail(400, "字段重复，请重新提交。")
			return
		}
	}
	token := sessionFormToken(r, relayFormScope)
	if token == "" || !hmac.Equal([]byte(token), []byte(f.Get("csrf"))) {
		fail(403, "页面凭据已失效，请刷新后重试。")
		return
	}
	action := f.Get("action")
	if _, ok := relayMessages[action]; !ok {
		fail(400, "未知的端口转发操作。")
		return
	}
	if action == "link_switch" {
		m.switchUplink(w, r)
		return
	}
	if strings.HasPrefix(action, "lan_") || strings.HasPrefix(action, "map_") {
		m.lanPost(w, r, action)
		return
	}
	switch action {
	case "setup", "clear", "start", "stop", "enable", "disable":
		tab = "setup"
	case "add", "edit", "remove":
		tab = "routes"
	}
	current, err = m.call(r.Context(), relayRequest{Action: "status"})
	if err != nil || !current.OK {
		fail(503, "未能读取本机转发服务。")
		return
	}
	req := relayRequest{Action: action}
	if action == "setup" || action == "clear" || tab == "routes" {
		rev := f.Get("revision")
		if !f.Has("revision") || rev != current.Revision {
			fail(409, "配置已改变，请刷新后重试。")
			return
		}
		req.ExpectedRevision = &rev
		if action == "clear" || action == "remove" {
			if f.Get("confirm") != "1" {
				fail(400, "请确认删除操作。")
				return
			}
		}
		if action != "clear" {
			config, err := relayUpdate(action, f, current)
			if err != nil {
				fail(400, err.Error())
				return
			}
			req.Action, req.Config = "save", &config
		}
	}
	finish := startIndicator(r, "relay-"+action)
	response, err := m.call(r.Context(), req)
	finish(err == nil && response.OK)
	if err != nil {
		fail(503, "未收到设备操作结果，请刷新确认。")
		return
	}
	if !response.OK {
		msg := response.Error
		if msg == "" {
			msg = "操作未完成，请刷新后重试。"
		}
		fail(409, msg)
		return
	}
	http.Redirect(w, r, relayModulePath+"?tab="+tab+"&result="+action, http.StatusSeeOther)
}

func relayExport(kind string, state relayState) (string, string, error) {
	if !state.Configured {
		return "", "", errors.New("请先保存网关设置和第一条映射。")
	}
	c := state.Config
	if err := relayCheck(c); err != nil {
		return "", "", err
	}
	hostKey, ok := relayKey(state.HostKey)
	if !ok {
		return "", "", errors.New("未取得有效的设备 SSH 主机公钥，请检查本机服务。")
	}
	switch kind {
	case "known_hosts":
		return "known_hosts", "jz02-relay " + hostKey + "\n", nil
	case "systemd":
		return "jz02-port-relay-edge.service", relayEdgeUnit, nil
	case "ssh-config":
		var out strings.Builder
		fmt.Fprintf(&out, "Host jz02-relay\n  HostName %s\n  Port %d\n", c.NodeHost, c.NodePort)
		out.WriteString(relaySSHOptions)
		for _, r := range c.Routes {
			fmt.Fprintf(&out, "  LocalForward 0.0.0.0:%d %s:%d\n", r.PublicPort, r.TargetIP, r.TargetPort)
		}
		return "ssh_config", out.String(), nil
	}
	return "", "", errors.New("未知的网关文件。")
}

const relaySSHOptions = `  User jz02-relay
  HostKeyAlias jz02-relay
  IdentityFile /etc/jz02-port-relay/id_ed25519
  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile /etc/jz02-port-relay/known_hosts
  GlobalKnownHostsFile /dev/null
  StrictHostKeyChecking yes
  UpdateHostKeys no
  BatchMode yes
  GatewayPorts yes
  ExitOnForwardFailure yes
  ForwardAgent no
  ServerAliveInterval 30
  ServerAliveCountMax 3
  ConnectTimeout 12
`

const relayEdgeUnit = `[Unit]
Description=JZ02 public TCP port forwarding
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
User=jz02-relay-edge
Group=jz02-relay-edge
ExecStart=/usr/bin/ssh -NT -F /etc/jz02-port-relay/ssh_config jz02-relay
Restart=always
RestartSec=5
UMask=0077
NoNewPrivileges=yes
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX

[Install]
WantedBy=multi-user.target
`
