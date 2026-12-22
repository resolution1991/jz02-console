package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSettingsRetryKeepsDraftAndReleasesVerifiedAttempt(t *testing.T) {
	const origin = "https://127.0.0.1:8443"
	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin(adminName, credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, fields url.Values, session *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, origin+path, strings.NewReader(fields.Encode()))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if session != nil {
			r.AddCookie(session)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, r)
		return out
	}
	login := post("/login", url.Values{"username": {adminName}, "password": {credential.Password}}, nil)
	if login.Code != http.StatusSeeOther {
		t.Fatalf("login returned %d", login.Code)
	}
	session := login.Result().Cookies()[0]
	const newPassword = "QA-private-hotspot-password"
	fields := url.Values{
		"op": {"wifi"}, "ssid": {"QA & Studio"}, "gateway": {"192.168.23.1"},
		"password": {newPassword}, "current_password": {credential.Password},
	}
	for i := 0; i <= maxSourceLogins; i++ {
		result := post("/settings", fields, session)
		if result.Code != http.StatusServiceUnavailable {
			t.Fatalf("retry %d with valid credentials returned %d", i, result.Code)
		}
		html := result.Body.String()
		if !strings.Contains(html, `value="QA &amp; Studio"`) || !strings.Contains(html, `value="192.168.23.1"`) {
			t.Fatal("failed hotspot edit lost submitted public fields")
		}
		if strings.Contains(html, newPassword) || strings.Contains(html, credential.Password) {
			t.Fatal("response echoed a password")
		}
	}
}

func TestSettingsResultIsBoundToIssuingSessionAndExpires(t *testing.T) {
	const origin = "https://127.0.0.1:8443/settings"
	app := &console{
		auth:      newAuthState(adminCredential{Name: "operator"}),
		templates: template.Must(template.New("console.html").Parse(`{{.Notice}} {{.ReconnectURL}}`)),
	}
	issued := httptest.NewRecorder()
	key, err := app.auth.issueSession(issued, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	session := issued.Result().Cookies()[0]
	req := httptest.NewRequest(http.MethodGet, origin, nil)
	req.AddCookie(session)
	if key != session.Value || !app.auth.activeSession(req, time.Now()) {
		t.Fatal("issuer did not return the active cookie identity")
	}
	redirect := httptest.NewRecorder()
	const target = "https://192.168.44.1:8443/"
	redirectSettingsResult(redirect, req, key, "wifi", target)
	result := redirect.Result().Cookies()[0]
	if redirect.Code != http.StatusSeeOther || redirect.Header().Get("Location") != "/settings" ||
		result.Name != resultCookie || !result.HttpOnly || !result.Secure || result.MaxAge <= 0 {
		t.Fatal("save did not redirect with a protected short-lived result")
	}
	read := func(receipt, account *http.Cookie) string {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, origin, nil)
		request.AddCookie(account)
		request.AddCookie(receipt)
		response := httptest.NewRecorder()
		app.settings(response, request)
		if response.Code != 200 || response.Result().Cookies()[0].MaxAge >= 0 {
			t.Fatal("result was not consumed")
		}
		return response.Body.String()
	}
	if !strings.Contains(read(result, session), target) {
		t.Fatal("valid receipt missing reconnect link")
	}
	other := httptest.NewRecorder()
	if _, err := app.auth.issueSession(other, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(read(result, other.Result().Cookies()[0])) != "" {
		t.Fatal("receipt replayed in another session")
	}
	tampered := *result
	tampered.Value = strings.Replace(result.Value, "192.168.44.1", "192.168.44.2", 1)
	if strings.TrimSpace(read(&tampered, session)) != "" {
		t.Fatal("modified receipt accepted")
	}
	payload := "wifi|" + target + "|" + strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	tampered.Value = payload + "|" + signSettingsResult(key, payload)
	if strings.TrimSpace(read(&tampered, session)) != "" {
		t.Fatal("expired receipt accepted")
	}
}
