package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"jz02-console/internal/indicator"
)

type hookTrace []string

func (trace *hookTrace) observe(r *http.Request) *http.Request {
	record := func(id, phase string) {
		*trace = append(*trace, id+"/"+phase)
	}
	return r.WithContext(context.WithValue(r.Context(), indicatorContextKey{}, record))
}

func (trace *hookTrace) expect(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(*trace, want) {
		t.Fatalf("indicator events %q, want %q", *trace, want)
	}
	for _, event := range *trace {
		id, phase, _ := strings.Cut(event, "/")
		if !indicator.Allowed(id, phase) {
			t.Errorf("production sender would drop event %q", event)
		}
	}
	*trace = nil
}

func TestIndicatorAuthHooks(t *testing.T) {
	const origin = "https://127.0.0.1:8443"
	cred, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin("owner", cred.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	h, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var trace hookTrace
	var cookie *http.Cookie
	remote := "192.0.2.2:8080"
	post := func(path string, f url.Values, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", origin+path, strings.NewReader(f.Encode()))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, trace.observe(r))
		if w.Code != status {
			t.Fatalf("%s returned %d want %d", path, w.Code, status)
		}
		return w
	}
	bad := url.Values{"username": {"owner"}, "password": {"invalid"}}
	for range maxSourceLogins {
		post("/login", bad, 401)
	}
	trace.expect(t)
	post("/login", bad, 429)
	trace.expect(t, "auth-limited/signal")
	remote = "192.0.2.3:8080"
	login := url.Values{"username": {"owner"}, "password": {cred.Password}}
	cookie = post("/login", login, 303).Result().Cookies()[0]
	trace.expect(t, "login/signal")
	post("/login", login, 303)
	trace.expect(t)
	for _, op := range []string{"wifi", "ssh"} {
		f := url.Values{"op": {op}, "current_password": {cred.Password}, "username": {"fixture"}, "password": {"pass-test"}, "confirm_password": {"pass-test"}, "ssid": {"test"}}
		post("/settings", f, 503) // No management socket in the fixture.
		trace.expect(t, "settings-"+op+"/start", "settings-"+op+"/error")
	}
	post("/logout", nil, 303)
	trace.expect(t, "logout/signal")
	post("/logout", nil, 303)
	trace.expect(t)
}

func TestIndicatorProxyHooks(t *testing.T) {
	// Cancel before dialing. Never contact the actual proxy service, even when
	// executing this suite on a deployed system.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cookie := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	auth := httptest.NewRequest("GET", proxyModulePath, nil)
	auth.AddCookie(cookie)
	for _, op := range []string{"stage", "refresh", "apply", "activate", "delete", "discard", "edit-rules", "mode-lte", "mode-lan", "enable", "disable", "select", "inventory", "delay", "rules"} {
		t.Run(op, func(t *testing.T) {
			f := url.Values{
				"csrf": {proxyCSRF(auth)}, "op": {op}, "confirm": {"1"},
				"digest": {strings.Repeat("a", 64)}, "source_yaml": {"rules: []"},
				"group": {"group"}, "node": {"node"}, "nodes": {`["node"]`}, "offset": {"0"},
			}
			if mode, ok := strings.CutPrefix(op, "mode-"); ok {
				f.Set("op", "mode")
				f.Set("mode", mode)
			}
			r := httptest.NewRequestWithContext(ctx, "POST", proxyModulePath, strings.NewReader(f.Encode()))
			r.AddCookie(cookie)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Accept", "application/json")
			w := httptest.NewRecorder()
			var trace hookTrace
			proxyModulePost(w, trace.observe(r))
			if w.Code != 503 {
				t.Fatalf("expected canceled broker call, got %d", w.Code)
			}
			switch op {
			case "rules", "inventory", "delay":
				trace.expect(t)
			default:
				trace.expect(t, "proxy-"+op+"/start", "proxy-"+op+"/error")
			}
		})
	}
}

func TestIndicatorBrokerHooks(t *testing.T) {
	path := testRelaySocket(t, func(req relayRequest) relayState {
		return relayState{OK: req.Action != "stop", LAN: &relayLANState{}, Link: &relayLinkState{}}
	})
	relay := relayModule{socket: path, linkSocket: path}
	sakura := sakuraModule{socket: path}
	docker := dockerModule{socket: path}
	const sakuraScope = "jz02-frpc-csrf-v1"
	cookie := &http.Cookie{Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	auth := httptest.NewRequest("GET", "/", nil)
	auth.AddCookie(cookie)
	for _, tc := range []struct {
		post              http.HandlerFunc
		scope, action, id string
		code              int
	}{
		{relay.post, relayFormScope, "start", "relay-start", 303},
		{relay.post, relayFormScope, "lan_start", "lan-start", 303},
		{relay.post, relayFormScope, "link_switch", "uplink-lte", 303},
		{relay.post, relayFormScope, "map_add", "map-add", 303},
		{relay.post, relayFormScope, "map_remove", "", 400},
		{sakura.post, sakuraScope, "start", "sakura-start", 303},
		{sakura.post, sakuraScope, "clear", "", 400},
		{docker.post, dockerCSRF, "pull", "docker-pull", 303},
		{docker.post, dockerCSRF, "stop", "docker-stop", 409},
		{docker.post, dockerCSRF, "remove", "", 400},
	} {
		f := url.Values{"csrf": {sessionFormToken(auth, tc.scope)}, "action": {tc.action}}
		switch tc.action {
		case "pull":
			f.Set("reference", "busybox")
		case "stop", "remove":
			f.Set("id", strings.Repeat("a", 64))
		case "link_switch":
			f.Set("mode", "lte")
		case "map_add", "map_remove":
			f.Set("revision", "")
			f.Set("name", "fixture")
			f.Set("public_port", "23500")
			f.Set("target_ip", "192.168.0.45")
			f.Set("target_port", "8096")
		}
		var trace hookTrace
		r := httptest.NewRequest("POST", "/", strings.NewReader(f.Encode()))
		r.AddCookie(cookie)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		tc.post(w, trace.observe(r))
		if w.Code != tc.code {
			t.Fatalf("%s returned %d want %d", tc.action, w.Code, tc.code)
		}
		switch tc.code {
		case 303:
			trace.expect(t, tc.id+"/start", tc.id+"/success")
		case 409:
			trace.expect(t, tc.id+"/start", tc.id+"/error")
		default:
			trace.expect(t)
		}
	}
}

// Keep the operation lists in sync with the sender's allowlist, including
// legacy public/LAN mapping actions which still have live handlers.
func TestIndicatorMutationCatalog(t *testing.T) {
	check := func(id string) {
		t.Helper()
		for _, phase := range []string{"start", "success", "error"} {
			if !indicator.Allowed(id, phase) {
				t.Errorf("missing %s/%s", id, phase)
			}
		}
	}
	for action := range dockerNotices {
		check("docker-" + action)
	}
	for action := range sakuraNotices {
		check("sakura-" + action)
	}
	for action := range relayMessages {
		switch {
		case action == "link_switch":
			check("uplink-lte")
			check("uplink-lan")
		case strings.HasPrefix(action, "map_") || strings.HasPrefix(action, "lan_"):
			check(strings.ReplaceAll(action, "_", "-"))
		default:
			check("relay-" + action)
		}
	}
}
