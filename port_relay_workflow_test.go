package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRelayTaskViewsAndSourceFailures(t *testing.T) {
	cfg := exampleRelayState()
	cfg.LAN = &relayLANState{Routes: cfg.Config.Routes, Phase: "stopped"}
	relay := testRelaySocket(t, func(_ relayRequest) relayState { return cfg })
	sakura := testRelaySocket(t, func(req relayRequest) relayState {
		if req.Action != "status" {
			t.Errorf("unexpected Sakura request: %s", req.Action)
		}
		return relayState{OK: true, Configured: true, Active: "active"}
	})
	link := testRelaySocket(t, func(req relayRequest) relayState {
		if req.Action != "link_status" {
			t.Errorf("unexpected uplink request: %s", req.Action)
		}
		return relayState{OK: true, Link: &relayLinkState{SavedSSID: "工作室"}}
	})
	render := func(m relayModule, tab string, wantCode int) string {
		t.Helper()
		w := httptest.NewRecorder()
		m.get(w, httptest.NewRequest(http.MethodGet, relayModulePath+"?tab="+tab, nil))
		if w.Code != wantCode {
			t.Fatalf("%s: HTTP %d", tab, w.Code)
		}
		return w.Body.String()
	}
	m := relayModule{socket: relay, linkSocket: link, sakuraSocket: sakura}
	for _, tab := range []string{"overview", "routes", "lan", "setup", "uplink"} {
		body := render(m, tab, 200)
		title := "服务发布"
		if tab == "uplink" {
			title = "上网方式"
		}
		if !strings.Contains(body, "<h1>"+title+"</h1>") || !strings.Contains(body, "<title>"+title+" · JZ02V10</title>") {
			t.Fatalf("wrong page title on %s", tab)
		}
		if got := strings.Contains(body, `name="public_port"`); got != (tab == "routes") {
			t.Fatalf("wrong mapping editor on %s", tab)
		}
		if !strings.Contains(body, `aria-label="服务发布"`) {
			t.Fatalf("missing task navigation on %s", tab)
		}
	}
	m.linkSocket = ""
	body := render(m, "overview", 200)
	for _, want := range []string{"检查上联", "access.example.com", "查看本机转发服务", "运行中"} {
		if !strings.Contains(body, want) {
			t.Errorf("uplink outage hid %q", want)
		}
	}
	m.socket = ""
	m.linkSocket = link
	body = render(m, "overview", 503)
	for _, want := range []string{"工作室", "运行中", "检查系统服务", "状态未知"} {
		if !strings.Contains(body, want) {
			t.Errorf("relay outage hid %q", want)
		}
	}
}

func TestRelayNeutralRouteSaveAndReturnPath(t *testing.T) {
	var routes []relayRoute
	rev := ""
	relay := testRelaySocket(t, func(req relayRequest) relayState {
		if req.Action == "routes_save" {
			if req.ExpectedRevision == nil || *req.ExpectedRevision != rev {
				t.Error("missing shared revision")
			}
			if (len(req.Routes) == 0) != req.ConfirmEmpty {
				t.Error("unexpected last deletion confirmation")
			}
			routes = req.Routes
			rev += "x"
		} else if req.Action != "status" {
			t.Errorf("unexpected operation: %s", req.Action)
		}
		return relayState{OK: true, LAN: &relayLANState{Routes: routes, Revision: rev, Phase: "stopped", Active: "inactive"}}
	})
	m := relayModule{socket: relay}
	cookie := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	req := httptest.NewRequest(http.MethodGet, relayModulePath, nil)
	req.AddCookie(cookie)
	f := url.Values{"csrf": {sessionFormToken(req, relayFormScope)}, "action": {"map_add"}, "revision": {""}, "name": {"服务"}, "public_port": {"18080"}, "target_ip": {"10.2.0.3"}, "target_port": {"8080"}, "next": {"setup"}}
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, relayModulePath, strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(cookie)
		m.post(w, r)
		return w
	}
	if w := post(); w.Code != 303 || w.Header().Get("Location") != relayModulePath+"?tab=setup&result=map_add" {
		t.Fatal("add did not return to setup")
	}
	f.Set("action", "map_remove")
	f.Set("original_port", "18080")
	f.Set("confirm", "1")
	if w := post(); w.Code != 409 {
		t.Fatal("removed stale mapping")
	}
	f.Set("revision", "x")
	f.Del("confirm")
	if w := post(); w.Code != 400 {
		t.Fatal("removed mapping without confirmation")
	}
	f.Set("confirm", "1")
	if w := post(); w.Code != 303 {
		t.Fatalf("last remove: %d", w.Code)
	}
	if relayReturnTo("//bad.example") != "" {
		t.Fatal("foreign return path")
	}
}

func TestRelayLANNextStepUsesObservedWiFi(t *testing.T) {
	cfg := exampleRelayState()
	yes, no := true, false
	cfg.LAN = &relayLANState{Routes: cfg.Config.Routes, Phase: "stopped", Active: "inactive", Authorized: &yes}
	cfg.Link = &relayLinkState{Mode: "lan", ActiveMode: "lte", SavedSSID: "备用网络"}
	body := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		(relayModule{}).render(w, httptest.NewRequest(http.MethodGet, relayModulePath, nil), "lan", cfg, 200, "")
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	v := relayView{State: cfg}
	next := v.LANNext()
	if next.Label != "连接已保存的 Wi-Fi" || !strings.Contains(next.Href, "next=lan#wifi") {
		t.Fatal(next)
	}
	for _, want := range []string{"连接已保存的 Wi-Fi", "启动并等待此 Wi-Fi", "开启开机启动", "USB 管理", "备用网络"} {
		if !strings.Contains(body(), want) {
			t.Fatalf("saved-but-offline LAN missed %q", want)
		}
	}
	cfg.Link.ActiveMode = "lan"
	cfg.Link.SSID = "备用网络"
	if got := v.WiFiStep(); got != "dhcp" {
		t.Fatal("missing address promoted to ready:", got)
	}
	cfg.Link.IP = "192.168.0.3"
	cfg.LAN.AuthorizationMatchesProfile = &no
	cfg.LAN.Active = "active"
	cfg.LAN.Phase = "waiting"
	if v.LANNext().Label != "重新授权当前 Wi-Fi" || !strings.Contains(body(), "请先停止局域网转发") {
		t.Fatal("no re-authorization guidance")
	}
	cfg.LAN.Phase = "listening"
	cfg.LAN.Address = "192.168.0.3"
	cfg.Link.ActiveMode = "lte"
	if v.LANNext().Label != "查看局域网地址" || strings.Contains(body(), "启动并等待此 Wi-Fi") {
		t.Fatal("observed worker listener should take precedence")
	}
	cfg.Link = nil
	cfg.LAN.Address = ""
	cfg.LAN.Phase = "stopped"
	if (relayView{State: cfg}).LANNext().Label != "检查 Wi-Fi 上联" {
		t.Fatal("unknown link reported ready")
	}
}
