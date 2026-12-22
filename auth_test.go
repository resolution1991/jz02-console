package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIssuedCredential(t *testing.T) {
	var output bytes.Buffer
	const supplied = "caller-picked password"
	if err := run([]string{"-issue-password"}, strings.NewReader(supplied), &output); err != nil {
		t.Fatal(err)
	}
	var credential issuedPassword
	if err := json.Unmarshal(output.Bytes(), &credential); err != nil {
		t.Fatal(err)
	}
	random, err := base64.RawURLEncoding.Strict().DecodeString(credential.Password)
	if err != nil || len(random) != 32 || credential.Password == supplied {
		t.Fatal("expected a canonical, independently generated 32-byte password")
	}
	digest := sha256.Sum256([]byte(credential.Password))
	if credential.Verifier != fmt.Sprintf("random-sha256-v1$%x", digest) {
		t.Fatal("unexpected generated credential verifier")
	}
	second, err := issueGeneratedPassword()
	if err != nil || second.Password == credential.Password {
		t.Fatal("password must be freshly generated each time")
	}
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte(credential.Verifier+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	verifier, err := readVerifier(file)
	if err != nil {
		t.Fatal(err)
	}
	if !verifier.matches(adminName, credential.Password) ||
		verifier.matches(adminName, supplied) ||
		verifier.matches(adminName, second.Password) ||
		verifier.matches("other", credential.Password) ||
		verifier.matches(adminName, credential.Password+"=") {
		t.Fatal("generated verifier did not enforce the expected credential")
	}
	if err := run([]string{"-issue-password", "-hash-password"}, nil, &output); err == nil {
		t.Fatal("issuer must not accept a supplied password hashing request")
	}
}

func TestPasswordUTF8ByteLimit(t *testing.T) {
	password := strings.Repeat("😀", 32)
	if !validPassword(password) || validPassword(password+"x") {
		t.Fatal("a new password must accept 128 UTF-8 bytes and reject 129")
	}
}

func TestLoginWithLegacyMultibytePassword(t *testing.T) {
	// This six-character, eighteen-byte password satisfied the former 16-byte minimum.
	const password = "旧口令兼容性"
	const encoded = "pbkdf2-sha256$180000$000102030405060708090a0b0c0d0e0f$fc786528e0659ad025c7a44ab45e4886b115efb9de580908ed54fbc9c41caabd"
	admin, err := parseAdmin(adminName, encoded)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://127.0.0.1:8443"
	form := url.Values{"username": {adminName}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, origin+"/login", strings.NewReader(form.Encode()))
	req.Header.Set("Origin", origin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/" {
		t.Fatalf("legacy login returned %d with location %q", response.Code, response.Header().Get("Location"))
	}
}

func TestConsoleAuthentication(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	const password = "unit-test password, unique"
	encoded, err := generateVerifier(strings.NewReader(password + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte(encoded+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	verifier, err := readVerifier(file)
	if err != nil {
		t.Fatal(err)
	}
	moduleHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler, err := newConsole(consoleConfig{Admin: adminCredential{Name: adminName, verifier: verifier}}, map[string]bool{"127.0.0.1": true}, []Module{
		{ID: "sample", Title: "Sample", Get: moduleHandler, Post: moduleHandler},
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, source string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, origin+path, strings.NewReader(form.Encode()))
		request.Header.Set("Origin", source)
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	get := func(target string, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, target, nil)
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	requireCode := func(response *httptest.ResponseRecorder, expected int) {
		t.Helper()
		if response.Code != expected {
			t.Fatalf("status %d, want %d", response.Code, expected)
		}
	}
	for _, path := range []string{"/", "/network", "/services", "/modules", "/modules/sample"} {
		response := get(origin+path, nil)
		requireCode(response, http.StatusSeeOther)
		wantLocation := "/login"
		if path != "/" {
			wantLocation += "?next=" + url.QueryEscape(path)
		}
		if response.Header().Get("Location") != wantLocation {
			t.Fatalf("missing redirect to login for %s", path)
		}
	}
	requireCode(get("http://127.0.0.1:18443/login", nil), http.StatusForbidden)
	requireCode(get("https://unrelated.example:18443/login", nil), http.StatusForbidden)
	requireCode(get(origin+"/login", nil), http.StatusOK)
	requireCode(get(origin+"/assets/style.css", nil), http.StatusOK)

	form := url.Values{"username": {"admin"}, "password": {password}}
	requireCode(post("/login", "https://unrelated.example", form, nil), http.StatusForbidden)
	requireCode(post("/login", origin, url.Values{"username": {"admin"}, "password": {"wrong password, long enough"}}, nil), http.StatusUnauthorized)
	login := post("/login", origin, form, nil)
	requireCode(login, http.StatusSeeOther)
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("expected a single session cookie")
	}
	session := cookies[0]
	if session.Name != sessionCookie || !session.Secure || !session.HttpOnly ||
		session.SameSite != http.SameSiteStrictMode || session.Path != "/" || session.Domain != "" || session.MaxAge <= 0 {
		t.Fatal("incomplete session cookie attributes")
	}
	requireCode(get(origin+"/modules/sample", session), http.StatusNoContent)
	requireCode(post("/modules/sample", "https://unrelated.example", nil, session), http.StatusForbidden)
	requireCode(post("/modules/sample", origin, nil, session), http.StatusNoContent)
	requireCode(post("/logout", "https://unrelated.example", nil, session), http.StatusForbidden)
	requireCode(get(origin+"/modules/sample", session), http.StatusNoContent)
	requireCode(post("/logout", origin, nil, session), http.StatusSeeOther)
	requireCode(get(origin+"/modules/sample", session), http.StatusSeeOther)
}

func TestModuleReauthenticationOnlyRetainsFailedAttempts(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := parseAdmin(adminName, credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}
	handler, err := newConsole(consoleConfig{Admin: admin}, map[string]bool{"127.0.0.1": true}, []Module{
		{ID: "protected", Title: "Protected", Get: endpoint, Post: endpoint, Reauthenticate: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	post := func(path string, form url.Values, expect int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, origin+path, strings.NewReader(form.Encode()))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != expect {
			t.Fatalf("status %d, want %d", w.Code, expect)
		}
		return w
	}
	login := post("/login", url.Values{"username": {adminName}, "password": {credential.Password}}, http.StatusSeeOther)
	cookie = login.Result().Cookies()[0]
	correct := url.Values{"current_password": {credential.Password}}
	for i := 0; i < maxSourceLogins+2; i++ {
		post("/modules/protected", correct, http.StatusNoContent)
	}
	incorrect := url.Values{"current_password": {"incorrect"}}
	for i := 0; i < maxSourceLogins-1; i++ {
		post("/modules/protected", incorrect, http.StatusUnauthorized)
	}
	post("/modules/protected", correct, http.StatusTooManyRequests)
}

func TestSessionLimitsAndExpiry(t *testing.T) {
	state := newAuth(passwordVerifier{})
	start := time.Now()
	sessionRequest := func(when time.Time) *http.Request {
		t.Helper()
		response := httptest.NewRecorder()
		if err := state.beginSession(response, when); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodGet, "https://127.0.0.1/", nil)
		request.AddCookie(response.Result().Cookies()[0])
		return request
	}
	first := sessionRequest(start)
	var latest *http.Request
	for i := 1; i <= maxSessions; i++ {
		latest = sessionRequest(start.Add(time.Duration(i) * time.Second))
	}
	now := start.Add(time.Minute)
	if state.activeSession(first, now) || !state.activeSession(latest, now) {
		t.Fatal("session eviction did not preserve the latest session")
	}
	if state.activeSession(latest, now.Add(sessionLifetime)) {
		t.Fatal("session continued after expiry")
	}
}

func TestLoginAttemptWindow(t *testing.T) {
	state := newAuth(passwordVerifier{})
	now := time.Now()
	for i := 0; i < maxSourceLogins; i++ {
		if !state.allowAttempt("192.168.69.10:45000", now) {
			t.Fatal("login refused before per-IP limit")
		}
	}
	if state.allowAttempt("192.168.69.10:45001", now) {
		t.Fatal("changing the source port bypassed login limit")
	}
	if !state.allowAttempt("192.168.69.11:45001", now) || !state.allowAttempt("192.168.69.10:45001", now.Add(loginWindow)) {
		t.Fatal("rate limit failed to distinguish source or expire")
	}
}
