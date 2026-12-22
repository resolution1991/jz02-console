package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProxyUnavailableHidesUnverifiedStateAndActions(t *testing.T) {
	for _, tab := range []string{"overview", "subscriptions", "nodes", "routing"} {
		w := httptest.NewRecorder()
		renderProxyPage(w, http.StatusOK, proxyModuleView{Tab: tab})
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, "暂时无法读取代理状态") ||
			strings.Contains(body, "data-confirm-title=") || strings.Contains(body, "尚未添加配置") ||
			strings.Contains(body, "当前没有已应用的配置") || strings.Contains(body, "已停用") {
			t.Errorf("%s should display the read error without inferring configuration or availability", tab)
		}
	}
}

func TestProxyOverviewPointsToDraftBeforeImport(t *testing.T) {
	w := httptest.NewRecorder()
	renderProxyPage(w, http.StatusOK, proxyModuleView{
		Available: true, State: proxyBrokerResponse{Draft: &proxyProfileSummary{Name: "候选配置"}},
	})
	body := w.Body.String()
	if !strings.Contains(body, "subscriptions#proxy-draft") || strings.Contains(body, "导入第一份配置") {
		t.Fatal("overview should direct a user with an existing draft to review it")
	}
}

func TestProxyEnhancedFormReceivesRecoverableJSONError(t *testing.T) {
	form := url.Values{"op": {"stage"}, "tab": {"subscriptions"}, "source_yaml": {"user-entered-source"}}
	r := httptest.NewRequest(http.MethodPost, proxyModulePath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	proxyModulePost(w, r)
	var result struct {
		OK    bool
		Error string
	}
	if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
		result.OK || result.Error == "" || strings.Contains(w.Body.String(), "user-entered-source") {
		t.Fatal("form errors must remain machine-readable without echoing the input")
	}
}

func TestProxyReportsIndependentPinnedUplink(t *testing.T) {
	for _, pinned := range []string{"lan", "lte", ""} {
		w := httptest.NewRecorder()
		renderProxyPage(w, http.StatusOK, proxyModuleView{Available: true, State: proxyBrokerResponse{
			Mode: "lan", RelayUplink: pinned,
		}})
		body := w.Body.String()
		if strings.Contains(body, "无线模式与穿透出口不一致") != (pinned == "lte") {
			t.Fatalf("incorrect conflict reported when LAN proxy has %q pinned uplink", pinned)
		}
		for _, action := range []string{"/modules/port-relay?tab=lan", "/modules/port-relay?tab=uplink", "https://192.168.68.1:8443/"} {
			if !strings.Contains(body, action) {
				t.Errorf("missing radio recovery action %q", action)
			}
		}
	}
}
