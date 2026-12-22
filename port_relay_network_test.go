package main

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testRelaySocket(t *testing.T, dispatch func(req relayRequest) relayState) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "jrelay")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(3 * time.Second))
			var req relayRequest
			if err := json.NewDecoder(c).Decode(&req); err != nil {
				t.Error(err)
			} else {
				json.NewEncoder(c).Encode(dispatch(req))
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done; os.RemoveAll(dir) })
	return path
}
func TestRelayLocalMappingsAndSwitch(t *testing.T) {
	var lastAction string
	lan := relayLANState{Revision: "a", Active: "inactive", Phase: "stopped"}
	socket := testRelaySocket(t, func(req relayRequest) relayState {
		if req.Action != "status" {
			lastAction = req.Action
		}
		switch req.Action {
		case "status":
		case "lan_save":
			if req.ExpectedRevision == nil || *req.ExpectedRevision != lan.Revision {
				t.Error("wrong LAN revision")
			}
			lan.Routes = req.Routes
			lan.Revision += "a"
		case "lan_start":
			lan.Active = "active"
			lan.Phase = "listening"
			lan.Address = "192.168.45.211"
		case "lan_stop":
			lan.Active = "inactive"
			lan.Phase = "stopped"
			lan.Address = ""
		case "lan_clear":
			lan.Routes = nil
		case "lan_enable":
			lan.Enabled = true
		case "lan_disable":
			lan.Enabled = false
		default:
			t.Errorf("wrong relay broker request %s", req.Action)
		}
		return relayState{OK: true, LAN: &lan}
	})
	const secret = "valid-only-in-body-123"
	link := testRelaySocket(t, func(req relayRequest) relayState {
		switch req.Action {
		case "link_switch":
			if req.Mode == "lan" && req.WiFiPassword != secret {
				t.Error("missing credential or wrong network")
			}
			if req.Mode == "lte" && (req.SSID != "" || req.WiFiPassword != "") {
				t.Error("LTE requested with credentials")
			}
		case "link_status":
		default:
			t.Errorf("unexpected link request %s", req.Action)
		}
		return relayState{OK: true, Link: &relayLinkState{Mode: "lan", ActiveMode: "lte", Interface: "wwan0", GuardMode: "lan", DefaultInterface: "wwan0", NodeInterface: "wlan0", NodeHost: "node.example", SavedSSID: "工作室"}}
	})
	m := relayModule{socket: socket, linkSocket: link}
	cookie := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	fake := httptest.NewRequest("GET", relayModulePath, nil)
	fake.AddCookie(cookie)
	csrf := sessionFormToken(fake, relayFormScope)
	run := func(method, qs string, f url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, relayModulePath+qs, strings.NewReader(f.Encode()))
		r.AddCookie(cookie)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		if method == "GET" {
			m.get(w, r)
		} else {
			m.post(w, r)
		}
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Header().Get("Location"), secret) {
			t.Fatal("reflected Wi-Fi password")
		}
		return w
	}
	get := func(tab string) string {
		t.Helper()
		w := run("GET", "?tab="+tab, nil)
		if w.Code != 200 {
			t.Fatalf("%s got %d", tab, w.Code)
		}
		return w.Body.String()
	}
	f := url.Values{"action": {"lan_add"}, "csrf": {csrf}, "revision": {"a"}, "name": {"相册"}, "public_port": {"30120"}, "target_ip": {"192.168.45.10"}, "target_port": {"8096"}}
	post := func(status int) {
		t.Helper()
		w := run("POST", "", f)
		if w.Code != status {
			t.Fatalf("%s got %d, want %d", f.Get("action"), w.Code, status)
		}
	}
	if !strings.Contains(get("lan"), "尚无映射") {
		t.Error("LAN-only unconfigured state unavailable")
	}
	post(303)
	f.Set("name", "音乐")
	f.Set("public_port", "30121")
	post(409)
	f.Set("revision", "aa")
	post(303)
	f.Set("action", "lan_start")
	post(303)
	for _, want := range []string{"192.168.45.211:30120", "192.168.45.211:30121", `href="http://192.168.45.211:30120/"`, `href="https://192.168.45.211:30121/"`} {
		if !strings.Contains(get("lan"), want) {
			t.Error("missing live URL:", want)
		}
	}
	if !strings.Contains(get("setup"), "沿用已有的 2 条服务映射") {
		t.Error("new edge does not reuse shared mappings")
	}
	f.Set("action", "lan_stop")
	post(303)
	if strings.Contains(get("lan"), "192.168.45.211:30120") {
		t.Error("published stale LAN address when stopped")
	}
	for _, action := range []string{"lan_enable", "lan_disable", "lan_clear"} {
		f.Set("action", action)
		f.Set("revision", "aaa")
		f.Set("confirm", "1")
		post(303)
	}
	if lastAction != "lan_clear" {
		t.Error("unexpected management broker")
	}
	for _, want := range []string{"SIM 蜂窝", "工作室", "wwan0", "wlan0", "node.example", "frpc 出口限制", "USB"} {
		if !strings.Contains(get("uplink"), want) {
			t.Errorf("uplink page missing %s", want)
		}
	}
	f = url.Values{"action": {"link_switch"}, "csrf": {csrf}, "mode": {"lan"}, "ssid": {"工作室"}, "wifi_password": {secret}}
	post(303)
	f.Set("mode", "lte")
	post(303)
	f.Set("mode", "bad")
	post(400)
	f.Set("csrf", "")
	post(403)
}

func TestUplinkFailureReportsPostSwitchState(t *testing.T) {
	for _, refreshFails := range []bool{false, true} {
		switched := false
		socket := testRelaySocket(t, func(req relayRequest) relayState {
			if req.Action == "link_switch" {
				switched = true
				return relayState{OK: false, Error: "切换失败，已请求恢复。"}
			}
			if switched && refreshFails {
				return relayState{OK: false}
			}
			if switched {
				return relayState{OK: true, Link: &relayLinkState{Mode: "lte", Interface: "restored-if"}}
			}
			return relayState{OK: true, Link: &relayLinkState{Mode: "lte", Interface: "before-change-if"}}
		})
		f := url.Values{"action": {"link_switch"}, "mode": {"lan"}, "ssid": {"test"}, "wifi_password": {"fixture-only-secret"}}
		r := httptest.NewRequest("POST", relayModulePath, strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.ParseForm()
		w := httptest.NewRecorder()
		(relayModule{linkSocket: socket}).switchUplink(w, r)
		body := w.Body.String()
		if w.Code != 409 || strings.Contains(body, "before-change-if") || strings.Contains(body, "fixture-only-secret") {
			t.Fatal("switch error showed stale state or credentials")
		}
		if refreshFails && !strings.Contains(body, "暂时无法读取切换后的网络状态") {
			t.Fatal("missing unavailable state")
		}
		if !refreshFails && !strings.Contains(body, "restored-if") {
			t.Fatal("missing fresh rollback state")
		}
	}
}
