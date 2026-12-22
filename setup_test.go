package main

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstSetupAndAccountChange(t *testing.T) {
	const origin = "https://127.0.0.1:8443"
	token, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "admin.json")
	handler, err := newConsole(consoleConfig{
		AdminPath:   path,
		SetupDigest: sha256.Sum256([]byte(token.Password)),
	}, map[string]bool{"127.0.0.1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var events hookTrace
	request := func(method, route, source string, fields url.Values, cookie *http.Cookie, expected int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, origin+route, strings.NewReader(fields.Encode()))
		req.Header.Set("Origin", source)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, events.observe(req))
		if response.Code != expected {
			t.Fatalf("%s %s got %d want %d", method, route, response.Code, expected)
		}
		return response
	}
	start := request("GET", "/", origin, nil, nil, 303)
	if start.Header().Get("Location") != "/setup" {
		t.Fatal("unconfigured console did not require setup")
	}
	const firstPass = "test-123"
	const shortPass = "测试1234😀" // Seven Unicode code points.
	form := url.Values{
		"username":         {"owner"},
		"password":         {shortPass},
		"confirm_password": {shortPass},
		"setup_token":      {token.Password},
	}
	request("POST", "/setup", origin, form, nil, 400)
	form.Set("password", firstPass)
	form.Set("confirm_password", firstPass)
	request("POST", "/setup", "https://example.invalid", form, nil, 403)
	forged := url.Values{
		"username": {"owner"}, "password": {firstPass}, "confirm_password": {firstPass},
	}
	request("POST", "/setup?setup_token="+token.Password, origin, forged, nil, 401)
	events.expect(t)
	initial := request("POST", "/setup", origin, form, nil, 303)
	events.expect(t, "setup/start", "setup/success")
	first := initial.Result().Cookies()[0]
	request("POST", "/setup", origin, form, nil, 303)
	request("GET", "/modules/development.md", origin, nil, nil, 303)
	request("GET", "/modules/development.md", origin, nil, first, 200)
	change := url.Values{"op": {"admin"}, "username": {"operator"}, "current_password": {firstPass}}
	request("POST", "/settings", "https://example.invalid", change, first, 403)
	updated := request("POST", "/settings", origin, change, first, 303)
	events.expect(t, "settings-admin/start", "settings-admin/success")
	second := updated.Result().Cookies()[0]
	request("GET", "/settings", origin, nil, first, 303)
	request("GET", "/settings", origin, nil, second, 200)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatal("account store is readable by other users")
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), firstPass) || strings.Contains(string(data), token.Password) {
		t.Fatal("state contains a plaintext password or setup token")
	}
	persisted, err := loadConsoleConfig(path, "", "", "")
	if err != nil || !persisted.Admin.matches("operator", firstPass) || persisted.Admin.matches("owner", firstPass) {
		t.Fatal("persisted administrator did not retain the renamed account")
	}

	const nextPass = "测试12345😀" // Eight Unicode code points.
	change.Set("password", shortPass)
	change.Set("confirm_password", shortPass)
	request("POST", "/settings", origin, change, second, 400)
	change.Set("password", nextPass)
	change.Set("confirm_password", nextPass)
	request("POST", "/settings", origin, change, second, 303)
	login := url.Values{"username": {"operator"}, "password": {firstPass}}
	request("POST", "/login", origin, login, nil, 401)
	login.Set("password", nextPass)
	request("POST", "/login", origin, login, nil, 303)
	events.expect(t, "settings-admin/start", "settings-admin/success", "login/signal")
}

func TestAdminStatePrecedesLegacyVerifier(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "legacy")
	statePath := filepath.Join(dir, "admin.json")
	legacy, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(legacy.Verifier+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := loadConsoleConfig(statePath, legacyPath, "", "")
	if err != nil || !config.Admin.matches("admin", legacy.Password) {
		t.Fatal("existing verifier did not migrate")
	}
	if err := saveAdmin(statePath, config.Admin, true); err == nil {
		t.Fatal("initial provisioning clobbered existing account")
	}
	if err := os.WriteFile(statePath, []byte("malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConsoleConfig(statePath, legacyPath, "", ""); err == nil {
		t.Fatal("malformed account silently fell back to the previous verifier")
	}
}
