package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestProbeRoutesAndResources(t *testing.T) {
	const header = "Iface Destination Gateway Flags RefCnt Use Metric Mask\n"
	table := header +
		"wwan0 00000000 00000000 0001 0 0 700 00000000\n" +
		"usb0 00000000 00000000 0000 0 0 1 00000000\n" +
		"wlan0 00000000 0101010A 0003 0 0 600 00000000\n" +
		"other 00000000 bad-route 0003 0 0 50 00000000\n"
	if name, ok := probeRoute(table); !ok || name != "wlan0" {
		t.Fatalf("default %q known=%v", name, ok)
	}
	if name, ok := probeRoute(header); name != "" || !ok {
		t.Fatal("empty table must be distinguishable from read failure")
	}
	if _, ok := probeRoute(""); ok {
		t.Fatal("missing route table accepted")
	}
	for raw, want := range map[string]int{
		"MemTotal: 9 kB\nMemAvailable: 1 kB": 88,
		"MemTotal: 9 kB\nMemAvailable: 0 kB": 100,
		"MemTotal: 9 kB":                     -1, "MemTotal: 9 kB\nMemAvailable: 10 kB": -1,
	} {
		if got := probeMemory(raw); got != want {
			t.Errorf("memory %q = %d, want %d", raw, got, want)
		}
	}
	if probeDisk(10, 2, 1) != 89 || probeDisk(0, 0, 0) != -1 || probeDisk(12, 13, 0) != -1 {
		t.Fatal("disk rounding or missing metrics")
	}
}

func TestProbeFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(dir+path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(ips ...netip.Addr) sample {
		var s sample
		s.readLocal(dir, ips)
		return s
	}
	if s := read(); s.ProxyMode != "lte" || s.ProxyEnabled || s.Switching || s.LanPhase != "" {
		t.Fatalf("empty: %+v", s)
	}
	const proxy = "/var/lib/jz02-proxy/"
	const status = "/run/jz02-relay-lan/status.json"
	write(proxy+"mode.json", `{"mode":"lan"}`)
	write(proxy+"enabled", "")
	write(proxy+".lan-transaction", "")
	write(status, `{"phase":"listening","address":"10.0.0.1"}`)
	if s := read(netip.MustParseAddr("10.0.0.1")); s.LanPhase != "listening" || !s.ProxyEnabled || s.ProxyMode != "lan" || !s.Switching {
		t.Fatalf("station: %+v", s)
	}
	if s := read(netip.MustParseAddr("10.0.0.2")); s.LanPhase != "waiting" {
		t.Fatal("accepted stale listening address")
	}
	if err := os.Remove(dir + proxy + ".lan-transaction"); err != nil {
		t.Fatal(err)
	}
	write("/etc/jz02-console/.wifi-transaction", "")
	write(proxy+"mode.json", `{"mode":"invalid"}`)
	write(status, `{"phase":"listening","address":"8.8.8.8"}`)
	if s := read(netip.MustParseAddr("8.8.8.8")); s.LanPhase != "waiting" || !s.Switching || s.ProxyMode != "" {
		t.Fatalf("public address/invalid mode: %+v", s)
	}
	write(status, `{"phase":"error"}`)
	if read().LanPhase != "error" {
		t.Fatal("error was lost")
	}
	write(status, `{"phase":"error"}`+strings.Repeat(" ", 8193))
	if read().LanPhase != "" {
		t.Fatal("oversized status accepted")
	}
	if err := os.Remove(dir + status); err != nil {
		t.Fatal(err)
	}
	write("/target", `{"phase":"waiting"}`)
	if err := os.Symlink(dir+"/target", dir+status); err != nil {
		t.Fatal(err)
	}
	if read().LanPhase != "" {
		t.Fatal("followed relay status symlink")
	}
}

func TestProbeUnitResponse(t *testing.T) {
	if sig := dbus.SignatureOf([]unitRow{}).String(); sig != "a(ssssssouso)" {
		t.Fatalf("wrong systemd signature %s", sig)
	}
	var rows []unitRow
	raw := [][]any{
		{"jz02-mihomo.service", "", "loaded", "activating", "auto-restart", "", dbus.ObjectPath("/unit"), uint32(0), "", dbus.ObjectPath("/")},
		{"docker.service", "", "loaded", "active", "running", "", dbus.ObjectPath("/unit"), uint32(0), "", dbus.ObjectPath("/")},
		{"ssh.service", "", "not-found", "inactive", "dead", "", dbus.ObjectPath("/unit"), uint32(0), "", dbus.ObjectPath("/")},
	}
	if err := dbus.Store([]any{raw}, &rows); err != nil {
		t.Fatal(err)
	}
	m := unitStates(rows)
	if m["jz02-mihomo"] != "auto-restart" || m["docker"] != "active" || m["ssh"] != "" {
		t.Fatalf("bad unit states: %#v", m)
	}
}

func TestProbeSignals(t *testing.T) {
	sig := &dbus.Signal{Path: systemdPath + "/unit/jz02_2drelay_2dlan_2eservice", Name: properties + ".PropertiesChanged",
		Body: []any{systemdBus + ".Unit", map[string]dbus.Variant{"ActiveState": dbus.MakeVariant("active")}, []string{}}}
	if !probeChanged(sig) {
		t.Fatal("missed managed unit")
	}
	sig.Path = systemdPath + "/unit/other_2eservice"
	if probeChanged(sig) {
		t.Fatal("unrelated unit")
	}
	sig.Body = []any{nmBus + ".Device.Wireless", map[string]dbus.Variant{"Bitrate": dbus.MakeVariant(uint32(0))}, []string{}}
	if probeChanged(sig) {
		t.Fatal("irrelevant signal")
	}
	sig.Body[2] = []string{"Mode"}
	if !probeChanged(sig) {
		t.Fatal("missed wireless mode invalidation")
	}
}

func TestObserveWithoutBus(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent/indicators-test")
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", "/nonexistent/indicators-test")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	refresh := make(chan struct{}, 1)
	output := make(chan sample)
	done := make(chan struct{})
	go func() { defer close(done); observe(ctx, refresh, output) }()
	for i := 0; i < 2; i++ {
		select {
		case s := <-output:
			if len(s.Units) > 0 || s.WiFi != "" {
				t.Fatal("fabricated bus state")
			}
		case <-ctx.Done():
			t.Fatalf("missing sample %d", i)
		}
		if i == 0 {
			refresh <- struct{}{}
		}
	}
	close(refresh)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observer did not exit")
	}
}
