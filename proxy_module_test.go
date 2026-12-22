package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProxyImportAcceptsExactlyOneBodySource(t *testing.T) {
	const yaml = "rules:\n  - MATCH,DIRECT\n"
	var upload bytes.Buffer
	multipartBody := multipart.NewWriter(&upload)
	file, err := multipartBody.CreateFormFile("source_file", "配置.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte(yaml)); err != nil {
		t.Fatal(err)
	}
	if err := multipartBody.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, query, body, contentType string
		wantURL, wantYAML              string
		wantErr                        bool
	}{
		{"file", "", upload.String(), multipartBody.FormDataContentType(), "", yaml, false},
		{"paste ignores query", "?source_url=https%3A%2F%2Finvalid.test", url.Values{"source_yaml": {yaml}}.Encode(), "application/x-www-form-urlencoded", "", yaml, false},
		{"url", "", url.Values{"source_url": {"https://subscription.test/profile"}}.Encode(), "application/x-www-form-urlencoded", "https://subscription.test/profile", "", false},
		{"mixed sources", "", url.Values{"source_url": {"https://subscription.test/profile"}, "source_yaml": {yaml}}.Encode(), "application/x-www-form-urlencoded", "", "", true},
		{"query only", "?source_yaml=bad", "", "application/x-www-form-urlencoded", "", "", true},
		{"oversized yaml", "", url.Values{"source_yaml": {strings.Repeat("a", proxyImportLimit+1)}}.Encode(), "application/x-www-form-urlencoded", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, proxyModulePath+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			if err := parseProxyForm(req); err != nil {
				t.Fatal(err)
			}
			if req.MultipartForm != nil {
				defer req.MultipartForm.RemoveAll()
			}
			gotURL, gotYAML, err := proxyImportSource(req)
			if (err != nil) != tc.wantErr || gotURL != tc.wantURL || gotYAML != tc.wantYAML {
				t.Fatalf("source selection did not match expectations; err=%v", err)
			}
		})
	}
}

func TestProxyTemplateEscapesSummaryAndUsesDraftRevision(t *testing.T) {
	const sensitive = "https://private.invalid/subscription-token"
	digest := strings.Repeat("a", 64)
	state := proxyBrokerResponse{
		OK: true, Ready: true, Wan: true, Wlan: true, CanRefresh: true,
		Draft: &proxyProfileSummary{
			Source: sensitive, Digest: digest, Meta: proxyMeta{
				Nodes: 1, RuleCount: 2, Protocols: []string{"ss"},
				NodeNames: []string{"<unsafe>"},
			},
		},
	}
	w := httptest.NewRecorder()
	renderProxyPage(w, http.StatusOK, proxyModuleView{Available: true, State: state, Tab: "subscriptions"})
	html := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(html, sensitive) || strings.Contains(html, "<unsafe>") ||
		!strings.Contains(html, "&lt;unsafe&gt;") || !strings.Contains(html, `name="digest" value="`+digest+`"`) {
		t.Fatal("draft preview did not safely preserve its displayed and submitted metadata")
	}
}

func TestProxyConfirmationUsesSessionInsteadOfPassword(t *testing.T) {
	const origin = "https://127.0.0.1:18443"
	credential, err := issueGeneratedPassword()
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := parseVerifier(credential.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newConsole(consoleConfig{Admin: adminCredential{Name: adminName, verifier: verifier}},
		map[string]bool{"127.0.0.1": true}, registeredModules)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, source string, fields url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, origin+path, strings.NewReader(fields.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", source)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	login := url.Values{"username": {adminName}, "password": {credential.Password}}
	first := post("/login", origin, login, nil).Result().Cookies()[0]
	second := post("/login", origin, login, nil).Result().Cookies()[0]
	req := httptest.NewRequest(http.MethodGet, origin+proxyModulePath, nil)
	req.AddCookie(first)
	token := proxyCSRF(req)
	if token == "" || token == first.Value {
		t.Fatal("the module requires an independent session-bound token")
	}
	fields := url.Values{"op": {"select"}, "group": {""}, "node": {""}, "csrf": {token}}
	check := func(source string, cookie *http.Cookie, status int, contains string) {
		t.Helper()
		response := post(proxyModulePath, source, fields, cookie)
		if response.Code != status || !strings.Contains(response.Body.String(), contains) {
			t.Errorf("proxy authorization returned %d, expected %d and %q", response.Code, status, contains)
		}
	}
	if denied := post(proxyModulePath, origin, fields, nil); denied.Code != http.StatusSeeOther || denied.Header().Get("Location") != "/login" {
		t.Fatal("a proxy action without a session must redirect to login")
	}
	check("https://elsewhere.invalid", first, http.StatusForbidden, "当前管理页面")
	check(origin, second, http.StatusForbidden, "页面凭据")
	check(origin, first, http.StatusBadRequest, "确认弹窗")
	fields.Set("confirm", "1")
	// Empty names are rejected by the module before any request to the device broker.
	check(origin, first, http.StatusBadRequest, "策略组或节点无效")
}

func TestProxyTemplateDisplaysOnlyUsableLANEndpoint(t *testing.T) {
	lan := proxyBrokerResponse{
		OK: true, Enabled: true, Running: true, Ready: true, Attached: true, Wlan: true,
		Mode: "lan", LANIP: "192.168.5.18", LANPrefix: 24, ProxyPort: 17890,
		LANSSID: "Router <name>", SavedSSID: "Router <name>",
	}
	cases := []struct {
		name  string
		state proxyBrokerResponse
		want  []string
		avoid []string
	}{
		{"LAN can connect", lan, []string{
			"Router &lt;name&gt;", "192.168.5.18/24", "<code>17890</code>",
			"可连接", "停用局域网代理", `value="lan" checked`,
		}, []string{"Router <name>", "停用透明代理"}},
		{"LAN address missing", proxyBrokerResponse{
			Mode: "lan", Enabled: true, Running: true, Ready: true, Attached: true, ProxyPort: 17890,
		}, []string{"等待 DHCP 分配地址"}, []string{"可连接", "<code>17890</code>"}},
		{"LTE default", proxyBrokerResponse{Enabled: true, Attached: true}, []string{
			"Wi-Fi 客户端 IPv4", "停用透明代理", `value="lte" checked`,
		}, []string{"下游设备如何连接", "停用局域网代理"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			renderProxyPage(w, http.StatusOK, proxyModuleView{Available: true, State: tc.state})
			if w.Code != http.StatusOK {
				t.Fatalf("page rendering failed: %v", w.Code)
			}
			for _, expected := range tc.want {
				if !strings.Contains(w.Body.String(), expected) {
					t.Errorf("page missing %q", expected)
				}
			}
			for _, unwanted := range tc.avoid {
				if strings.Contains(w.Body.String(), unwanted) {
					t.Errorf("page displayed %q", unwanted)
				}
			}
		})
	}
}
