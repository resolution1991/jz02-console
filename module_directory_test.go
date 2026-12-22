package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModuleDirectoryReflectsRegisteredDestinations(t *testing.T) {
	module := Module{
		ID: "sample", Title: "备注", Get: func(w http.ResponseWriter, r *http.Request) {},
		Tabs: []ModuleTab{{Key: "note", Title: "编辑备注"}},
	}
	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin("owner", credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://127.0.0.1:8443"
	handler, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, []Module{module})
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRequest("POST", origin+"/login", strings.NewReader("username=owner&password="+credential.Password))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", origin)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, login)
	if res.Code != 303 {
		t.Fatalf("login returned %d", res.Code)
	}
	session := res.Result().Cookies()[0]
	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest("GET", origin+path, nil)
		req.AddCookie(session)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s returned %d", path, w.Code)
		}
		return w.Body.String()
	}
	directory := get("/modules")
	if !strings.Contains(directory, "/modules/sample?tab=note") || strings.Contains(directory, "/modules/lte-proxy") {
		t.Fatal("directory did not reflect the installed modules")
	}
	guide := get("/modules/docs/development")
	if !strings.Contains(guide, "查看 Go 源码") || !strings.Contains(guide, "module_host_note.go") || !strings.Contains(guide, "{{.}}") {
		t.Fatal("guide is missing the literal, copyable example")
	}
	if !strings.Contains(get("/modules/development.md"), "package main") {
		t.Fatal("raw guide unavailable")
	}
	app := console{modules: []ModuleCard{{Href: "/modules/sample", Tabs: module.Tabs}}}
	if got := app.signInDestination("/modules/sample?tab=note&debug=1"); got != "/modules/sample?tab=note" {
		t.Fatal(got)
	}
	for _, tabs := range [][]ModuleTab{
		{{Key: "a", Title: " "}}, {{Key: "../", Title: "操作"}}, {{Key: "a", Title: "一"}, {Key: "a", Title: "二"}},
	} {
		module.Tabs = tabs
		if _, err := newConsole(consoleConfig{}, map[string]bool{}, []Module{module}); err == nil {
			t.Fatal("invalid tab registration accepted")
		}
	}
}
