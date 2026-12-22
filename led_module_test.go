package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLEDCommand(t *testing.T) {
	for _, mode := range ledModes {
		f := url.Values{"csrf": {"token"}, "action": {"apply"}, "confirm": {"1"}, "effect": {mode.Key}}
		colors := "000000"
		if mode.Key != "off" {
			f.Set("brightness", "100")
			f.Set("period_ms", strconv.Itoa(mode.Default))
			f.Set("color", "#00ffff")
			colors = "00FFFF"
			if mode.Key == "gradient" {
				f.Add("color", "#FF00FF")
				colors += " FF00FF"
			}
		}
		cmd, _, err := ledCommand(f)
		want := "set manual 10 0 " + mode.Key + " " + strconv.Itoa(mode.Default) + " 100 " + colors
		if err != nil || cmd != want {
			t.Errorf("command %q error %v, want %q", cmd, err, want)
		}
		if mode.Key != "off" {
			for _, period := range []int{mode.Min - 1, mode.Max + 1} {
				f.Set("period_ms", strconv.Itoa(period))
				if _, _, err = ledCommand(f); err == nil {
					t.Errorf("accepted invalid period %d for %s", period, mode.Key)
				}
			}
		}
	}
	for _, bad := range []url.Values{
		{"effect": {"slow", "fast"}}, {"effect": {"blink"}}, {"effect": {"gradient"}},
		{"color": {"#FF0000\nreset"}}, {"color": {"#1C2"}}, {"color": {"#FF0000", "#00FF00"}},
		{"effect": {"gradient"}, "color": make([]string, 9)},
		{"effect": {"off"}}, {"period_ms": {"not a duration"}}, {"brightness": {"0"}}, {"brightness": {"101"}},
		{"source": {"alert"}}, {"priority": {"250"}}, {"duration": {"0"}}, {"confirm": {"0"}}, {"action": {"reset"}},
	} {
		f := url.Values{"action": {"apply"}, "confirm": {"1"}, "effect": {"slow"}, "brightness": {"80"}, "period_ms": {"2000"}, "color": {"#FF0000"}}
		for k, v := range bad {
			f[k] = v
		}
		if cmd, _, err := ledCommand(f); err == nil {
			t.Errorf("accepted %v as %q", bad, cmd)
		}
	}
}

func TestLEDAuthenticatedOperations(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin("owner", credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	state := ledState{OK: true, Active: ledSetting{Source: "default", Effect: "steady", Brightness: 100, Colors: []string{"FF0000"}}}
	var brokerErr error
	module := ledModule{call: func(_ context.Context, cmd string) (ledState, error) {
		if cmd != "status" {
			writes = append(writes, cmd)
		}
		return state, brokerErr
	}}
	handler, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, []Module{module.module()})
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	request := func(method, path, from string, form url.Values, code int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", from)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s got %d, want %d", method, path, w.Code, code)
		}
		return w
	}
	request("GET", ledModulePath, origin, nil, 303)
	request("POST", ledModulePath, origin, nil, 303)
	login := func() *http.Cookie {
		res := request("POST", "/login", origin, url.Values{"username": {"owner"}, "password": {credential.Password}}, 303)
		return res.Result().Cookies()[0]
	}
	cookie = login()
	page := request("GET", ledModulePath, origin, nil, 200)
	if !strings.Contains(page.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatal("status refresh blocked by policy")
	}
	for _, part := range []string{"设备默认", "当前常亮", "多色渐变", "慢闪烁", "快闪烁", "呼吸", "熄灭", "预览 10 秒", "应用灯效", "恢复默认", `data-initial="#FF0000 `, `/modules/led" aria-current="page"`} {
		if !strings.Contains(page.Body.String(), part) {
			t.Errorf("missing %q", part)
		}
	}
	for _, asset := range []string{"led.css", "led.js"} {
		request("GET", "/assets/"+asset, origin, nil, 200)
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if len(csrf) != 2 {
		t.Fatal("no CSRF")
	}
	f := url.Values{"csrf": {csrf[1]}, "action": {"apply"}, "effect": {"gradient"}, "brightness": {"63"}, "period_ms": {"5000"}, "color": {"#ff0000", "#0012fa", "#fefeff"}}
	first := cookie
	cookie = nil
	cookie = login()
	post := func(status int) { request("POST", ledModulePath, origin, f, status) }
	post(403)
	cookie = first
	request("POST", ledModulePath, "https://unrelated.invalid", f, 403)
	post(400)
	f.Set("action", "preview")
	post(303)
	state.Active = ledSetting{Source: "preview", Remaining: 8723, Effect: "gradient", Period: 5000, Brightness: 63, Colors: []string{"FF0000", "0012FA", "FEFEFF"}}
	live := request("GET", ledModulePath+"?part=live", origin, nil, 200).Body.String()
	if !strings.Contains(live, `data-remaining="8723"`) || strings.Contains(live, "led-editor") {
		t.Fatal("bad preview refresh")
	}
	f.Set("action", "apply")
	f.Set("confirm", "1")
	post(303)
	f = url.Values{"csrf": {csrf[1]}, "action": {"reset"}}
	post(400)
	f.Set("confirm", "1")
	post(303)
	if !slices.Equal(writes, []string{"set preview 200 10000 gradient 5000 63 FF0000 0012FA FEFEFF", "set manual 10 0 gradient 5000 63 FF0000 0012FA FEFEFF", "reset"}) {
		t.Fatalf("unexpected writes %q", writes)
	}
	state.OK = false
	post(409)
	brokerErr = errors.New("offline")
	if strings.Contains(request("GET", ledModulePath, origin, nil, 503).Body.String(), "led-editor") {
		t.Fatal("editor available while offline")
	}
}

func TestLEDPacketTransport(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux SOCK_SEQPACKET required")
	}
	path := filepath.Join(t.TempDir(), "led.sock")
	server, err := net.Listen("unixpacket", path)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := ledClient(path)
	for _, reply := range []string{
		`{"ok":true,"active":{"source":"default","effect":"steady","period_ms":0,"brightness":100,"colors":["FF0000"]},"manual":null}`,
		`{"ok":true}`, strings.Repeat("x", 4100), "{",
	} {
		done := make(chan string, 1)
		go func() {
			conn, err := server.Accept()
			if err != nil {
				done <- "no connection"
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			var b [256]byte
			n, _ := conn.Read(b[:])
			conn.Write([]byte(reply))
			done <- string(b[:n])
		}()
		state, err := client(t.Context(), "status")
		valid := strings.Contains(reply, "steady")
		if (err == nil) != valid || valid && !state.OK {
			t.Fatalf("response %v, %v", state, err)
		}
		if cmd := <-done; cmd != "status" {
			t.Errorf("command %q", cmd)
		}
	}
}

func TestLEDAutomaticLegend(t *testing.T) {
	for _, tc := range []struct {
		id, label string
		countdown int64
	}{
		{"auto-hotspot", "热点已开，无默认出口", 0},
		{"job-docker-import", "拉取或导入 Docker 镜像", 0},
		{"msg-login", "登录管理台", 1200},
		{"msg-error-proxy-apply", "操作失败或结果未确认", 1200},
	} {
		s := ledSetting{Source: tc.id, Remaining: 1200}
		if s.Countdown() != tc.countdown || !strings.Contains(s.Origin(), tc.label) {
			t.Errorf("wrong legend for %s", tc.id)
		}
	}
}
