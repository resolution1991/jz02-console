package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Exercise the real authenticated router, form handlers and Unix socket protocol.
// The fixture replaces only the device broker, so no systemd configuration changes.
func TestSakuraModuleAuthenticatedOperations(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	const path = "/modules/sakurafrp"
	const secret = "regressionfixture0123456789"
	root, err := os.MkdirTemp("", "sfs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var writes []map[string]any
	var server sync.WaitGroup
	server.Add(1)
	go func() {
		defer server.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			var request map[string]any
			if err := json.NewDecoder(conn).Decode(&request); err != nil {
				conn.Close()
				t.Errorf("broker request: %v", err)
				return
			}
			action := request["action"]
			if action != "status" && action != "logs" {
				mu.Lock()
				writes = append(writes, request)
				mu.Unlock()
			}
			response := map[string]any{
				"ok": true, "configured": true, "tunnel_ids": "123,456",
				"active": "inactive", "enabled": false, "version": "test-version",
			}
			if action == "logs" {
				response["logs"] = "log-entry <script>untrusted</script>"
			}
			json.NewEncoder(conn).Encode(response)
			conn.Close()
		}
	}()
	defer func() { listener.Close(); server.Wait() }()

	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin("owner", credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	h, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, []Module{newSakuraModule(socket)})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, dst, from string, fields url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+dst, strings.NewReader(fields.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", from)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Header().Get("Location"), secret) {
			t.Fatal("response disclosed the SakuraFrp access token")
		}
		return w
	}
	if res := call("GET", path, origin, nil, nil); res.Code != 303 {
		t.Fatal("anonymous access permitted")
	}
	login := func() *http.Cookie {
		w := call("POST", "/login", origin, url.Values{"username": {"owner"}, "password": {credential.Password}}, nil)
		if w.Code != 303 || len(w.Result().Cookies()) == 0 {
			t.Fatalf("login returned %d", w.Code)
		}
		return w.Result().Cookies()[0]
	}
	first, second := login(), login()
	get := call("GET", path+"?tab=config", origin, nil, first)
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(get.Body.String())
	if get.Code != 200 || len(csrf) != 2 {
		t.Fatalf("SakuraFrp configuration form unavailable (%d)", get.Code)
	}
	for _, want := range []string{"127.0.0.1:17443", "本地 IP", "官方分配的节点", "/modules/port-relay?tab=setup", "https://www.natfrp.com/tunnel/"} {
		if !strings.Contains(get.Body.String(), want) {
			t.Errorf("missing tunnel configuration guidance %q", want)
		}
	}
	overview := call("GET", path, origin, nil, first).Body.String()
	for _, want := range []string{"?tab=config", "/modules/port-relay?tab=lan", "/modules/port-relay?tab=uplink", "/modules/lte-proxy?tab=overview"} {
		if !strings.Contains(overview, want) {
			t.Errorf("missing service access path %q", want)
		}
	}
	form := url.Values{"csrf": {csrf[1]}, "action": {"save"}, "token": {secret}, "tunnel_ids": {"123,456"}}
	for _, test := range []struct {
		source string
		cookie *http.Cookie
		status int
	}{{origin, nil, 303}, {"https://other.invalid", first, 403}, {origin, second, 403}} {
		if got := call("POST", path, test.source, form, test.cookie).Code; got != test.status {
			t.Errorf("unauthorized write returned %d, want %d", got, test.status)
		}
	}
	form.Set("tunnel_ids", "123,123")
	if got := call("POST", path+"?tunnel_ids=456", origin, form, first).Code; got != http.StatusBadRequest {
		t.Fatalf("invalid IDs accepted by form handler (status %d)", got)
	}
	form.Set("tunnel_ids", "123， 456")
	for _, action := range []string{"save", "start", "stop", "enable", "disable"} {
		form.Set("action", action)
		if action != "save" {
			form.Del("token")
			form.Del("tunnel_ids")
		}
		if got := call("POST", path, origin, form, first).Code; got != 303 {
			t.Fatalf("action %s returned %d", action, got)
		}
	}
	form.Set("action", "save")
	form.Set("token", "")
	form.Set("tunnel_ids", "456")
	if got := call("POST", path+"?token=ignored", origin, form, first).Code; got != http.StatusSeeOther {
		t.Fatalf("updating IDs with stored token returned %d", got)
	}
	form = url.Values{"csrf": {csrf[1]}, "action": {"clear"}}
	if got := call("POST", path, origin, form, first).Code; got != http.StatusBadRequest {
		t.Fatalf("unconfirmed clear returned %d", got)
	}
	form.Set("confirm_clear", "1")
	if got := call("POST", path, origin, form, first).Code; got != http.StatusSeeOther {
		t.Fatalf("confirmed clear returned %d", got)
	}
	logPage := call("GET", path+"?tab=logs", origin, nil, first)
	if logPage.Code != 200 || !strings.Contains(logPage.Body.String(), "log-entry") || strings.Contains(logPage.Body.String(), "<script>untrusted</script>") {
		t.Fatal("logs must be accessible and HTML-escaped")
	}
	mu.Lock()
	defer mu.Unlock()
	expected := []string{"save", "start", "stop", "enable", "disable", "save", "clear"}
	if len(writes) != len(expected) {
		t.Fatalf("broker received %d writes, want %d", len(writes), len(expected))
	}
	for i, action := range expected {
		if writes[i]["action"] != action {
			t.Fatalf("unexpected action at position %d", i)
		}
	}
	retained, _ := writes[len(writes)-2]["token"].(string)
	if retained != "" || writes[len(writes)-2]["tunnel_ids"] != "456" {
		t.Fatal("updating IDs overwrote a saved token")
	}
	if writes[0]["token"] != secret || writes[0]["tunnel_ids"] != "123,456" {
		t.Fatal("configuration lost in transit")
	}
}
