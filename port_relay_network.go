package main

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type relayLANState struct {
	Routes                      []relayRoute `json:"routes"`
	Revision                    string       `json:"revision"`
	Enabled                     bool         `json:"enabled"`
	AuthorizationMatchesProfile *bool        `json:"authorization_matches_profile"`
	Authorized                  *bool        `json:"authorized"`
	Active                      string       `json:"active"`
	Phase                       string       `json:"phase"`
	Address                     string       `json:"address"`
	Detail                      string       `json:"detail"`
}

func (s relayLANState) ListeningAddress() string {
	ip, err := netip.ParseAddr(s.Address)
	if s.Phase != "listening" || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return ""
	}
	return ip.String()
}
func (s relayLANState) PhaseLabel() string {
	switch s.Phase {
	case "listening":
		return "正在监听"
	case "waiting":
		return "等待 Wi-Fi 网络"
	case "error":
		return "监听异常"
	case "stopped":
		return "已停止"
	default:
		return "未取得监听状态"
	}
}
func (s relayLANState) AuthorizationMismatch() bool {
	return s.AuthorizationMatchesProfile != nil && !*s.AuthorizationMatchesProfile
}
func (s relayLANState) AuthorizationLabel() string {
	if s.ListeningAddress() != "" {
		return "已授权当前 Wi-Fi"
	}
	if s.AuthorizationMismatch() {
		return "授权对应其他 Wi-Fi 配置"
	}
	if s.Authorized == nil {
		return "授权状态未知"
	}
	if *s.Authorized {
		return "已保存网络授权"
	}
	return "尚未授权"
}
func (s relayLANState) Busy() bool { return (sakuraState{Active: s.Active}).Busy() }

type relayLinkState struct {
	GuardMode        string   `json:"guard_mode"`
	Mode             string   `json:"mode"`
	ActiveMode       string   `json:"active_mode"`
	Interface        string   `json:"interface"`
	IP               string   `json:"ip"`
	SSID             string   `json:"ssid"`
	SavedSSID        string   `json:"saved_ssid"`
	DefaultInterface string   `json:"default_interface"`
	DNS              []string `json:"dns"`
	NodeSource       string   `json:"node_source"`
	NodeHost         string   `json:"node_host"`
	NodeIP           string   `json:"node_ip"`
	NodeInterface    string   `json:"node_interface"`
	ProxyEnabled     bool     `json:"proxy_enabled"`
	Notice           string   `json:"notice"`
}

func (relayLinkState) ModeLabel(mode string) string {
	switch mode {
	case "lte":
		return "SIM 蜂窝"
	case "lan", "wifi":
		return "上游 Wi-Fi"
	default:
		return "未确定"
	}
}
func (m relayModule) switchUplink(w http.ResponseWriter, r *http.Request) {
	state, err := m.call(r.Context(), relayRequest{Action: "link_status"})
	fail := func(code int, msg string) { m.render(w, r, "uplink", state, code, msg) }
	if err != nil || !state.OK || state.Link == nil {
		fail(503, "未能读取网络上联，请刷新重试。")
		return
	}
	f := r.PostForm
	req := relayRequest{Action: "link_switch", Mode: f.Get("mode")}
	switch req.Mode {
	case "lte":
	case "lan":
		req.SSID, req.WiFiPassword = f.Get("ssid"), f.Get("wifi_password")
		if !utf8.ValidString(req.SSID) || len(req.SSID) > 32 || strings.IndexFunc(req.SSID, unicode.IsControl) >= 0 {
			fail(400, "Wi-Fi 名称须为最多 32 字节的可见文本。")
			return
		}
		if len(req.WiFiPassword) > 64 || !utf8.ValidString(req.WiFiPassword) || strings.IndexFunc(req.WiFiPassword, unicode.IsControl) >= 0 {
			fail(400, "Wi-Fi 密码格式无效。")
			return
		}
	default:
		fail(400, "请选择 SIM 蜂窝或 Wi-Fi 上联。")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(95 * time.Second))
	finish := startIndicator(r, "uplink-"+req.Mode)
	resp, switchErr := m.call(r.Context(), req)
	finish(switchErr == nil && resp.OK)
	if switchErr != nil || !resp.OK {
		// A timed-out switch may already have changed the radio or rolled back.
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		latest, statusErr := m.call(ctx, relayRequest{Action: "link_status"})
		state = latest
		msg := resp.Error
		code := http.StatusConflict
		if switchErr != nil {
			code = http.StatusServiceUnavailable
			msg = "未收到切换结果。请通过 USB 管理入口重新连接并刷新状态。"
		}
		if msg == "" || (req.WiFiPassword != "" && strings.Contains(msg, req.WiFiPassword)) {
			msg = "切换未完成。请检查上游网络及所填凭据。"
		}
		if req.Mode == "lan" {
			msg += " 请核对 2.4 GHz Wi-Fi 的名称与密码。"
		}
		if statusErr != nil || !state.OK || state.Link == nil {
			state = relayState{}
			msg += " 暂时无法读取切换后的网络状态，请刷新。"
		}
		fail(code, msg)
		return
	}
	tab := "uplink"
	if req.Mode == "lan" && f.Get("next") == "lan" {
		tab = "lan"
	}
	http.Redirect(w, r, relayModulePath+"?tab="+tab+"&result=link_switch", 303)
}

func makeLANRequest(f *http.Request, action string, state relayLANState) (relayRequest, error) {
	req := relayRequest{Action: action}
	switch action {
	case "lan_start", "lan_stop", "lan_enable", "lan_disable":
		return req, nil
	}
	form := f.PostForm
	rev := form.Get("revision")
	if !form.Has("revision") || rev != state.Revision {
		return req, errLANConflict
	}
	req.ExpectedRevision = &rev
	if action == "lan_clear" || action == "lan_remove" || action == "map_remove" {
		if form.Get("confirm") != "1" {
			return req, errors.New("请确认移除操作。")
		}
		if action == "lan_clear" {
			return req, nil
		}
	}
	if strings.HasPrefix(action, "map_") {
		req.Action = "routes_save"
		if action == "map_remove" && len(state.Routes) == 1 && state.Routes[0].PublicPort == relayFormPort(form, "original_port") {
			req.Routes = []relayRoute{}
			req.ConfirmEmpty = true
			return req, nil
		}
		routes, err := relayUpdateRoutes(strings.TrimPrefix(action, "map_"), form, state.Routes)
		req.Routes = routes
		return req, err
	}
	routes, err := relayUpdateRoutes(strings.TrimPrefix(action, "lan_"), form, state.Routes)
	if err != nil {
		return req, err
	}
	req.Action, req.Routes = "lan_save", routes
	return req, nil
}

var errLANConflict = errors.New("服务映射已改变，请刷新后重试。")

func (m relayModule) lanPost(w http.ResponseWriter, r *http.Request, action string) {
	current, err := m.call(r.Context(), relayRequest{Action: "status"})
	tab := "lan"
	if strings.HasPrefix(action, "map_") || action == "lan_add" || action == "lan_edit" || action == "lan_remove" {
		tab = "routes"
	}
	fail := func(code int, msg string) { m.render(w, r, tab, current, code, msg) }
	if err != nil || !current.OK || current.LAN == nil {
		fail(503, "未能读取局域网服务状态。")
		return
	}
	req, err := makeLANRequest(r, action, *current.LAN)
	if err != nil {
		code := 400
		if errors.Is(err, errLANConflict) {
			code = 409
		}
		fail(code, err.Error())
		return
	}
	finish := startIndicator(r, strings.ReplaceAll(action, "_", "-"))
	response, err := m.call(r.Context(), req)
	finish(err == nil && response.OK)
	if err != nil {
		fail(503, "未收到设备操作结果，请刷新确认。")
		return
	}
	if !response.OK {
		msg := response.Error
		if msg == "" {
			msg = "局域网转发操作未完成。"
		}
		fail(409, msg)
		return
	}
	if action == "map_add" {
		if next := relayReturnTo(r.PostForm.Get("next")); next != "" {
			tab = next
		}
	}
	http.Redirect(w, r, relayModulePath+"?tab="+tab+"&result="+action, 303)
}
