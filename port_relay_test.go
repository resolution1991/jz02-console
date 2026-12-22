package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func exampleRelayState() relayState {
	wire := "\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20" + strings.Repeat("e", 32)
	key := "ssh-ed25519 " + base64.StdEncoding.EncodeToString([]byte(wire))
	return relayState{OK: true, Configured: true, HostKey: key, Revision: "fixture-revision", Active: "inactive", Config: relayConfig{
		GatewayHost: "access.example.com", NodeHost: "node.example.com", NodePort: 28001, PublicKey: key,
		Routes: []relayRoute{{Name: "NAS", PublicPort: 32222, TargetIP: "192.168.0.10", TargetPort: 443}},
	}}
}

func TestRelayExportUsesOnlyPinnedExplicitDestinations(t *testing.T) {
	s := exampleRelayState()
	_, sshConfig, err := relayExport("ssh-config", s)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HostName node.example.com", "Port 28001", "LocalForward 0.0.0.0:32222 192.168.0.10:443", "StrictHostKeyChecking yes", "HostKeyAlias jz02-relay"} {
		if !strings.Contains(sshConfig, want) {
			t.Error(want)
		}
	}
	_, hosts, err := relayExport("known_hosts", s)
	if err != nil || hosts != "jz02-relay "+s.HostKey+"\n" {
		t.Fatal("unusable host key pin")
	}
	for _, injected := range []string{"node\n  ProxyCommand /bin/false", "%h", "bad host", "-oProxyCommand=test", "127.0.0.999"} {
		s.Config.NodeHost = injected
		if _, _, err := relayExport("ssh-config", s); err == nil {
			t.Errorf("accepted %q", injected)
		}
	}
	s = exampleRelayState()
	s.HostKey += "\n* ssh-ed25519 forged"
	if _, _, err := relayExport("known_hosts", s); err == nil {
		t.Error("accepted additional pin")
	}
}

func TestRelayWebCRUDAndExport(t *testing.T) {
	dir, err := os.MkdirTemp("", "rweb")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	state := exampleRelayState()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			var req relayRequest
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				t.Error(err)
				conn.Close()
				continue
			}
			switch req.Action {
			case "status":
			case "save":
				if req.ExpectedRevision == nil || *req.ExpectedRevision != state.Revision {
					t.Error("missing revision")
				}
				state.Config = *req.Config
				state.Revision += "x"
			default:
				t.Errorf("unexpected broker operation %s", req.Action)
			}
			json.NewEncoder(conn).Encode(state)
			conn.Close()
		}
	}()
	defer func() { listener.Close(); wg.Wait() }()
	m := relayModule{socket: socket}
	cookie := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	request := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		if method == "GET" {
			m.get(w, r)
		} else {
			m.post(w, r)
		}
		return w
	}
	for _, tab := range []string{"setup", "routes", "overview"} {
		w := request("GET", relayModulePath+"?tab="+tab, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<h1>服务发布</h1>") {
			t.Fatalf("failed to render %s: %d", tab, w.Code)
		}
	}
	fake := httptest.NewRequest("GET", relayModulePath, nil)
	fake.AddCookie(cookie)
	f := url.Values{"csrf": {sessionFormToken(fake, relayFormScope)}, "action": {"add"}, "revision": {"fixture-revision"}, "name": {"音乐"}, "public_port": {"31000"}, "target_ip": {"192.168.0.8"}, "target_port": {"8096"}}
	if w := request("POST", relayModulePath, f); w.Code != 303 {
		t.Fatalf("add: %d", w.Code)
	}
	f.Set("action", "edit")
	f.Set("original_port", "31000")
	f.Set("target_port", "8081")
	if w := request("POST", relayModulePath, f); w.Code != 409 {
		t.Fatal("stale edit accepted")
	}
	f.Set("revision", "fixture-revisionx")
	if w := request("POST", relayModulePath, f); w.Code != 303 {
		t.Fatalf("edit: %d", w.Code)
	}
	out := request("GET", relayModulePath+"?file=ssh-config", nil)
	if !strings.Contains(out.Body.String(), "LocalForward 0.0.0.0:31000 192.168.0.8:8081") || out.Header().Get("Content-Disposition") == "" {
		t.Fatal("bad SSH export after edit")
	}
	f.Set("action", "remove")
	f.Set("revision", "fixture-revisionxx")
	if w := request("POST", relayModulePath, f); w.Code != 400 {
		t.Fatal("unconfirmed removal accepted")
	}
	f.Set("confirm", "1")
	if w := request("POST", relayModulePath, f); w.Code != 303 {
		t.Fatalf("remove: %d", w.Code)
	}
	if w := request("GET", relayModulePath+"?file=ssh-config", nil); strings.Contains(w.Body.String(), "31000") {
		t.Fatal("removed route exported")
	}
}

func TestRelayValidationRestoresOnlyEditedForm(t *testing.T) {
	state := exampleRelayState()
	state.LAN = &relayLANState{Routes: state.Config.Routes}
	m := relayModule{}
	render := func(state relayState, tab string, form url.Values) string {
		t.Helper()
		r := httptest.NewRequest("POST", relayModulePath, nil)
		r.PostForm = form
		w := httptest.NewRecorder()
		m.render(w, r, tab, state, http.StatusBadRequest, "请检查配置。")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("render returned %d", w.Code)
		}
		return w.Body.String()
	}
	form := url.Values{
		"action": {"setup"}, "gateway_host": {"entry.example.com"}, "node_host": {"test.example.com"},
		"node_port": {"31111"}, "public_key": {state.HostKey}, "name": {"初始服务"},
		"public_port": {"33333"}, "target_ip": {"10.0.0.11"}, "target_port": {"70000"},
	}
	empty := relayState{OK: true}
	expectFields := func(body string, values ...string) {
		t.Helper()
		for _, value := range values {
			if !strings.Contains(body, `value="`+value+`"`) {
				t.Errorf("value missing %q", value)
			}
		}
	}
	body := render(empty, "setup", form)
	expectFields(body, "entry.example.com", "test.example.com", "31111", state.HostKey)
	if strings.Contains(body, `name="public_port"`) {
		t.Fatal("public gateway page must link to the shared mapping editor")
	}
	form.Set("public_key", "-----BEGIN OPENSSH PRIVATE KEY-----\nSHOULD-NEVER-RENDER\n-----END OPENSSH PRIVATE KEY-----")
	if body := render(empty, "setup", form); strings.Contains(body, "SHOULD-NEVER-RENDER") || strings.Contains(body, "OPENSSH PRIVATE KEY") {
		t.Fatal("private key reflected")
	}
	form.Set("action", "add")
	form.Set("name", "重复端口")
	form.Set("public_port", "32222")
	expectFields(render(state, "routes", form), "重复端口", "32222", "10.0.0.11")
	form.Set("action", "edit")
	form.Set("original_port", "32222")
	form.Set("name", "改名后")
	body = render(state, "routes", form)
	expectFields(body, "改名后", "32222", "10.0.0.11")
	if !strings.Contains(body, `data-saved-port="32222" open`) || !strings.Contains(body, `class="relay-route-name">NAS</span>`) {
		t.Fatal("edited row must reopen while its saved summary remains intact")
	}
}
