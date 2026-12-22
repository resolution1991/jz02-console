package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshotCacheSharesReadsAndInvalidates(t *testing.T) {
	var cache sampleCache[int]
	var samples atomic.Int32
	load := func() int { return int(samples.Add(1)) }
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 12; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			if got := cache.read(time.Hour, load); got != 1 {
				t.Errorf("concurrent request got sample %d", got)
			}
		}()
	}
	close(start)
	workers.Wait()
	cache.invalidate()
	if got := cache.read(0, load); got != 2 {
		t.Fatalf("read after write got %d", got)
	}
	if got := cache.read(time.Hour, load); got != 3 {
		t.Fatalf("read after expiry got %d", got)
	}
}

func TestDefaultIPv4RouteDistinguishesUnavailableAndNoRoute(t *testing.T) {
	header := "Iface Destination Gateway Flags RefCnt Use Metric Mask"
	withRoutes := strings.Join([]string{
		header,
		"wlan0 00000000 0101A8C0 0003 0 0 600 00000000",
		"usb0 00000000 00000000 0000 0 0 10 00000000", // Not up.
		"wwan0 00000000 0100000A 0003 0 0 70 00000000",
	}, "\n")
	for _, tc := range []struct {
		table, name, gateway string
		known                bool
	}{
		{"", "", "", false},
		{header, "", "", true},
		{withRoutes, "wwan0", "10.0.0.1", true},
		{header + "\nwwan0 00000000 00000000 0001 0 0 10 00000000", "wwan0", "直连", true},
	} {
		name, gateway, known := parseDefaultIPv4Route(tc.table)
		if name != tc.name || gateway != tc.gateway || known != tc.known {
			t.Errorf("route = (%q, %q, %t), want (%q, %q, %t)", name, gateway, known, tc.name, tc.gateway, tc.known)
		}
	}
}

func TestProxyReadsShareStateAndUnconfirmedWritesInvalidate(t *testing.T) {
	proxyStatusCache.invalidate()
	t.Cleanup(proxyStatusCache.invalidate)
	prime := func(mode string) proxyBrokerResponse {
		return proxyStatusCache.read(time.Hour, func() proxyBrokerResponse {
			return proxyBrokerResponse{OK: true, Mode: mode}
		})
	}
	prime("lte")
	if view := proxyModuleStatus(context.Background()); !view.Available || view.State.Mode != "lte" {
		t.Fatal("proxy page did not reuse the sampled device state")
	}
	// A canceled dial never reaches a broker and does not require a live device.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = requestProxyBroker(canceled, proxyBrokerRequest{Op: "inventory"})
	if state := prime("lan"); state.Mode != "lte" {
		t.Fatal("read-only inventory request discarded the shared sample")
	}
	_, err := requestProxyBroker(canceled, proxyBrokerRequest{Op: "mode", Mode: "lan"})
	if err == nil {
		t.Fatal("expected the device operation to be unconfirmed")
	}
	if state := prime("lan"); state.Mode != "lan" {
		t.Fatal("an unconfirmed write left pre-operation state in the cache")
	}
}

func TestSettingsSamplesDeviceStateWithoutCachingAccountOrDraft(t *testing.T) {
	a := &console{auth: newAuthState(adminCredential{Name: "first"})}
	a.configStatusCache.read(time.Hour, func() configResponse {
		state := configResponse{OK: true}
		state.WiFi.SSID = "sample network"
		return state
	})
	if view := a.settingsView(context.Background()); !view.Settings.Available || view.Settings.WiFiSSID != "sample network" {
		t.Fatal("settings page did not reuse the available device sample")
	}
	a.auth.replaceAdmin(adminCredential{Name: "second"})
	if view := a.settingsView(context.Background()); view.Settings.AdminUsername != "second" || view.Username != "second" {
		t.Fatal("settings page showed the cached account")
	}
	// No management socket exists for this console. The unconfirmed write
	// must still evict an otherwise fresh device sample.
	_, err := a.manage(context.Background(), configRequest{Op: "wifi"})
	if err == nil || a.settingsView(context.Background()).Settings.Available {
		t.Fatal("the settings page retained stale device state after a failed write")
	}
}

func TestManagementEntriesRequireMatchingBoundIPv4Port(t *testing.T) {
	rows := []InterfaceRow{
		{Name: "wlan0", Role: "Wi-Fi", Addresses: []string{"192.168.2.1/24", "192.168.2.9/24"}},
		{Name: "usb0", Addresses: []string{"192.168.68.1/24", "bad"}},
		{Name: "wwan0", Addresses: []string{"8.8.8.8/32"}},
	}
	entries := managementEntries(rows, []string{"127.0.0.1:8443", "192.168.2.1:8446", "192.168.70.1:8443", "8.8.8.8:8443", "192.168.68.1:0"})
	if len(entries) != 1 || entries[0].URL != "https://192.168.2.1:8446/" || entries[0].Interface != "wlan0" {
		t.Fatalf("unexpected management entries: %+v", entries)
	}
}

func TestServiceDiagnosisPrioritizesFailuresAndHandlesEmptyOutput(t *testing.T) {
	rows, failed := parseServiceStates("z.service loaded active running Z\nb.service loaded failed failed B\na.service loaded active running A\n")
	if failed != 1 || len(rows) != 3 || rows[0].Name != "b.service" || rows[1].Name != "a.service" {
		t.Fatalf("unexpected service order: %+v", rows)
	}
	if _, n := parseServiceStates("x.service loaded missing unknown X"); n != -1 {
		t.Fatal("unreadable service state appeared healthy")
	}
	if entries, n := parseServiceStates("\n"); n != 0 || len(entries) != 0 {
		t.Fatal("empty successful query must remain distinguishable from query failure")
	}
}

func TestOverviewFindingsUseOnlyObservedData(t *testing.T) {
	s := Snapshot{RouteKnown: true, DefaultInterface: "wwan0", Metrics: []Metric{{Label: "内存", Reading: "10", Percent: 43}}}
	if len(overviewFindings(s)) != 0 {
		t.Fatal("no issue is implied by a configured route")
	}
	s.DefaultInterface = ""
	s.Metrics = []Metric{{Label: "根分区", Reading: "8.2", Percent: 93}, {Label: "CPU 温度", Reading: "—", Percent: -1}}
	f := overviewFindings(s)
	if len(f) != 3 || f[0].Target != "/network#interfaces" || !strings.Contains(f[1].Title, "93%") || f[2].Detail != "CPU 温度" {
		t.Fatalf("unexpected findings: %+v", f)
	}
	s.RouteKnown = false
	if overviewFindings(s)[0].Title != "默认路由无法读取" {
		t.Fatal("unreadable route mistaken for no route")
	}
}
