package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDockerModuleThroughAuthenticatedRouter(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	id := strings.Repeat("a", 64)
	imageID := "sha256:" + strings.Repeat("b", 64)
	// Darwin limits Unix socket paths to 103 bytes.
	dir, err := os.MkdirTemp("", "dks")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "d")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan dockerRequest, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(3 * time.Second))
			var req dockerRequest
			if err = json.NewDecoder(c).Decode(&req); err == nil {
				requests <- req
				state := dockerState{OK: true}
				switch req.Action {
				case "list":
					state.Containers = []dockerContainer{{ID: id, Name: "fixture-container", State: "running"}}
					state.Images = []dockerImage{{ID: imageID, Tags: []string{"fixture-image:v1"}}}
					state.Volumes = []dockerVolume{{Name: "fixture-volume", Driver: "local"}}
				case "detail":
					state.Detail = dockerDetail{dockerContainer: dockerContainer{ID: id, Name: "fixture-container", State: "running"}}
				case "logs":
					state.Logs = "fixture-log <script>unsafe()</script>"
				case "run":
					state.CreatedID = id
				case "pull":
					if req.Reference == "missing" {
						state.OK = false
						state.Error = "镜像不存在。"
					}
				}
				json.NewEncoder(c).Encode(state)
			}
			c.Close()
		}
	}()
	defer func() { listener.Close(); <-done }()
	cred, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin("owner", cred.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	h, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, []Module{newDockerModule(socket)})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, from string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(form.Encode()))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Origin", from)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	requireRequest := func(w *httptest.ResponseRecorder, code int, want dockerRequest) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("response %d != %d: %s", w.Code, code, w.Body.String())
		}
		select {
		case got := <-requests:
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("broker saw %#v, want %#v", got, want)
			}
		default:
			t.Fatalf("missing request %#v", want)
		}
		if len(requests) != 0 {
			t.Fatal("unexpected extra Docker broker request")
		}
	}
	dst := dockerModulePath + "?id=" + id + "&view=logs"
	if r := request("GET", dst, origin, nil, nil); r.Code != 303 || r.Header().Get("Location") != "/login?next="+url.QueryEscape(dst) {
		t.Fatalf("unauthenticated bookmark did not preserve its target: %d %s", r.Code, r.Header().Get("Location"))
	}
	login := request("POST", "/login", origin, url.Values{"username": {"owner"}, "password": {cred.Password}}, nil)
	if login.Code != 303 || len(login.Result().Cookies()) == 0 {
		t.Fatal("could not establish session")
	}
	cookie := login.Result().Cookies()[0]
	for _, v := range []struct {
		target  string
		req     dockerRequest
		content string
	}{
		{"", dockerRequest{Action: "list", Tab: "containers"}, "fixture-container"},
		{"?tab=images", dockerRequest{Action: "list", Tab: "images"}, "fixture-image:v1"},
		{"?tab=volumes", dockerRequest{Action: "list", Tab: "volumes"}, "fixture-volume"},
		{"?id=" + id + "&view=inspect", dockerRequest{Action: "detail", ID: id}, "fixture-container"},
		{"?id=" + id + "&view=logs", dockerRequest{Action: "logs", ID: id}, "fixture-log"},
	} {
		w := request("GET", dockerModulePath+v.target, origin, nil, cookie)
		requireRequest(w, 200, v.req)
		if !strings.Contains(w.Body.String(), v.content) || strings.Contains(w.Body.String(), "<script>unsafe()</script>") {
			t.Fatalf("wrong or unescaped content for %s", v.target)
		}
	}
	csrfReq := httptest.NewRequest("GET", origin+dockerModulePath, nil)
	csrfReq.AddCookie(cookie)
	token := sessionFormToken(csrfReq, dockerCSRF)
	form := url.Values{"csrf": {token}, "action": {"stop"}, "id": {id}}
	if w := request("POST", dockerModulePath, "https://other.invalid", form, cookie); w.Code != 403 {
		t.Fatal("cross-origin action accepted")
	}
	form.Set("csrf", "invalid")
	if w := request("POST", dockerModulePath, origin, form, cookie); w.Code != 403 {
		t.Fatal("invalid token accepted")
	}
	form.Set("csrf", token)
	for _, action := range []string{"start", "stop", "restart", "remove", "remove-image", "run", "pull"} {
		form = url.Values{"csrf": {token}, "action": {action}, "id": {id}}
		want := dockerRequest{Action: action, ID: id}
		switch action {
		case "remove", "remove-image":
			if action == "remove-image" {
				form.Set("id", imageID)
				want.ID = imageID
			}
			if w := request("POST", dockerModulePath, origin, form, cookie); w.Code != 400 {
				t.Fatal("deletion without confirmation accepted")
			}
			form.Set("confirm", "1")
		case "run":
			form.Set("id", imageID)
			form.Set("name", "fixture")
			form.Set("command", "httpd -f")
			form.Set("host_port", "8081")
			form.Set("container_port", "80")
			form.Set("memory_mb", "24")
			want = dockerRequest{Action: action, ID: imageID, Name: "fixture", Command: "httpd -f", MemoryMB: 24, HostPort: 8081, ContainerPort: 80}
		case "pull":
			form.Del("id")
			form.Set("reference", "busybox:stable")
			want = dockerRequest{Action: action, Reference: "busybox:stable"}
		}
		w := request("POST", dockerModulePath, origin, form, cookie)
		requireRequest(w, 303, want)
		dst, err := url.Parse(w.Header().Get("Location"))
		if err != nil || dst.Path != dockerModulePath || dst.Query().Get("result") != action {
			t.Fatalf("unexpected redirect for %s", action)
		}
		if action == "run" && (dst.Query().Get("id") != id || dst.Query().Get("view") != "inspect") {
			t.Fatal("run did not return to the new container")
		}
	}
	form.Set("reference", "missing")
	w := request("POST", dockerModulePath, origin, form, cookie)
	requireRequest(w, 409, dockerRequest{Action: "pull", Reference: "missing"})
	if !strings.Contains(w.Body.String(), "镜像不存在。") {
		t.Fatal("broker failure missing from page")
	}
	if len(requests) != 0 {
		t.Fatal("unconsumed requests")
	}
}

func TestDockerValidatesOperationFields(t *testing.T) {
	image := "sha256:" + strings.Repeat("3", 64)
	base := url.Values{"action": {"run"}, "id": {image}, "name": {"web"}}
	for _, v := range []struct{ key, value string }{
		{"id", strings.Repeat("a", 12)}, {"name", "-oops"}, {"command", "a\x00b"}, {"memory_mb", "129"},
		{"host_port", "8090"}, {"container_port", "80"}, {"action", "exec"}, {"bind", "/"},
	} {
		form := make(url.Values)
		for k, value := range base {
			form[k] = value
		}
		form.Set(v.key, v.value)
		if _, msg := dockerForm(form); msg == "" {
			t.Errorf("accepted invalid %s", v.key)
		}
	}
	for _, port := range []string{"443", "5037", "8443", "17890", "65536"} {
		base.Set("host_port", port)
		base.Set("container_port", "80")
		if _, msg := dockerForm(base); msg == "" {
			t.Errorf("accepted host port %s", port)
		}
	}
	if _, msg := dockerForm(url.Values{"action": {"pull"}, "reference": {"a b"}}); msg == "" {
		t.Fatal("accepted whitespace in image reference")
	}
	if _, msg := dockerForm(url.Values{"action": {"pull"}, "reference": {"busybox", "alpine"}}); msg == "" {
		t.Fatal("accepted duplicate reference")
	}
	if _, ok := dockerDestination(url.Values{"id": {"123"}, "view": {"logs"}}); ok {
		t.Fatal("accepted truncated ID")
	}
}
