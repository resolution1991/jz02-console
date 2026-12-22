package main

import "testing"

func TestSignInDestination(t *testing.T) {
	app := console{modules: []ModuleCard{{Href: proxyModulePath, Tabs: proxyTabs}}}
	for input, want := range map[string]string{
		"/modules/lte-proxy?tab=routing&preview=draft&token=private": "/modules/lte-proxy?tab=routing&preview=draft",
		"/services": "/services",
		"/modules/lte-proxy?tab=nodes&token=private": "/modules/lte-proxy?tab=nodes",
		"/modules/lte-proxy?tab=unknown":             proxyModulePath,
		"//example.com/settings":                     "/",
		"https://elsewhere.example/services":         "/",
		"/logout":                                    "/",
		"/settings?op=wifi":                          "/settings",
		"/modules/unregistered":                      "/",
	} {
		if got := app.signInDestination(input); got != want {
			t.Errorf("signInDestination(%q) = %q, want %q", input, got, want)
		}
	}
}
