package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"jz02-console/internal/indicator"
)

func TestNetworkModes(t *testing.T) {
	for _, tc := range []struct {
		known             bool
		route, wifi, want string
	}{
		{false, "wlan0", "sta", "auto-unknown"},
		{true, "wwan0", "ap", "auto-lte"},
		{true, "wwan2", "", "auto-lte"},
		{true, "wlan0", "sta", "auto-wifi"},
		{true, "usb0", "ap", "auto-other"},
		{true, "", "ap", "auto-hotspot"},
		{true, "", "sta", "auto-local"},
		{true, "", "", "auto-offline"},
	} {
		s := sample{RouteKnown: tc.known, Route: tc.route, WiFi: tc.wifi}
		if got := network(s); got != tc.want {
			t.Errorf("network(%+v) = %q, want %q", s, got, tc.want)
		}
	}
}

func TestPolicyOverlays(t *testing.T) {
	type units = map[string]string
	for _, tc := range []struct {
		name string
		s    sample
		want string
	}{
		{"core before services", sample{RouteKnown: true, Route: "wwan0", Switching: true, Units: units{
			"NetworkManager": "auto-restart", "jz02-console": "failed", "docker": "failed", "ssh": "failed",
			"jz02-relay-lan": "active", "jz02-frpc": "active", "jz02-relay": "active",
		}, LanPhase: "error"}, "auto-core auto-service auto-lan-error auto-switch auto-both auto-lte"},
		{"proxy and ports", sample{RouteKnown: true, Route: "wlan0", ProxyMode: "lan", ProxyEnabled: true,
			Units:    units{"jz02-mihomo-lan": "active", "jz02-relay-lan": "active", "jz02-relay": "active"},
			LanPhase: "listening"}, "auto-proxy-lan auto-lan-listen auto-relay auto-wifi"},
		{"lte proxy", sample{RouteKnown: true, Route: "wwan0", ProxyMode: "lte", ProxyEnabled: true,
			Units: units{"jz02-mihomo": "active", "jz02-frpc": "active"}}, "auto-proxy-lte auto-frpc auto-lte"},
		{"wrong uplink", sample{RouteKnown: true, Route: "wwan0", ProxyMode: "lan", ProxyEnabled: true, Switching: true,
			Units: units{"jz02-mihomo-lan": "active", "jz02-relay-lan": "active"}, LanPhase: "waiting"},
			"auto-switch auto-lan-wait auto-proxy-wait auto-lte"},
		{"no route", sample{RouteKnown: true, Units: units{"jz02-relay": "active", "jz02-frpc": "active"}}, "auto-offline auto-both"},
		{"unknown route", sample{Units: units{"jz02-relay": "active"}}, "auto-unknown auto-relay"},
		{"stale listening file", sample{RouteKnown: true, Units: units{"jz02-led": "failed", "jz02-relay-lan": "inactive"}, LanPhase: "listening"}, "auto-offline"},
		{"unknown units", sample{RouteKnown: true, ProxyMode: "lte", ProxyEnabled: true}, "auto-offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p policy
			for i := range 2 {
				modes, msg := p.evaluate(tc.s, time.Unix(int64(i), 0))
				if msg != "" || !slices.Equal(modes, strings.Fields(tc.want)) {
					t.Fatalf("sample %d got %v %q, want %s and no event", i, modes, msg, tc.want)
				}
				for _, id := range modes {
					if _, ok := indicator.Find(id); !ok {
						t.Errorf("unknown mode %q", id)
					}
				}
			}
		})
	}
}

func TestPolicyTransitions(t *testing.T) {
	var p policy
	for i, tc := range []struct {
		known                bool
		route, service, want string
	}{
		{true, "", "inactive", ""},
		{true, "wwan0", "active", "msg-up"},
		{true, "wlan0", "active", "msg-up"},
		{false, "", "active", ""},
		{true, "wwan0", "inactive", "msg-stopped"},
		{true, "wwan0", "active", "msg-online"},
		{true, "", "inactive", "msg-down"},
		{true, "", "failed", ""},
		{true, "", "active", "msg-recovered"},
		{true, "", "active", ""},
	} {
		s := sample{RouteKnown: tc.known, Route: tc.route, Units: map[string]string{"docker": tc.service}}
		if _, got := p.evaluate(s, time.Unix(int64(i), 0)); got != tc.want {
			t.Errorf("transition %d got %q, want %q", i, got, tc.want)
		}
	}
}

func TestRecoveryRequiresCompleteSample(t *testing.T) {
	var p policy
	for i, s := range []sample{
		{Units: map[string]string{"jz02-console": "failed"}},
		{Units: nil},
		{Units: map[string]string{"jz02-console": "active"}, Memory: -1},
		{Units: map[string]string{"jz02-console": "active"}, Disk: -1},
		{Units: map[string]string{"jz02-console": "active"}},
		{Units: map[string]string{"jz02-console": "active"}},
	} {
		_, msg := p.evaluate(s, time.Unix(int64(i), 0))
		if (i == 4) != (msg == "msg-recovered") {
			t.Fatalf("step %d, unexpected recovery timing: %q", i, msg)
		}
	}
}

func TestPressureHysteresis(t *testing.T) {
	var p policy
	s := sample{RouteKnown: true, Units: map[string]string{}}
	for _, tc := range []struct {
		sec       int64
		mem, disk int
		want, msg string
	}{
		{0, 90, 99, "auto-offline", ""},
		{1, 91, 99, "auto-offline", ""},
		{29, 89, -1, "auto-offline", ""}, // sampling loss or a dip resets elapsed time
		{30, 90, 90, "auto-offline", ""},
		{59, 100, 90, "auto-offline", ""},
		{60, 90, 90, "auto-disk auto-memory auto-offline", ""},
		{61, 85, 89, "auto-disk auto-memory auto-offline", ""},
		{62, 84, 85, "auto-disk auto-offline", ""},
		{63, 84, 84, "auto-offline", "msg-recovered"},
		{64, 84, 84, "auto-offline", ""},
	} {
		s.Memory, s.Disk = tc.mem, tc.disk
		modes, msg := p.evaluate(s, time.Unix(tc.sec, 0))
		if strings.Join(modes, " ") != tc.want || msg != tc.msg {
			t.Errorf("at %ds: got %v %q, want %q %q", tc.sec, modes, msg, tc.want, tc.msg)
		}
	}
}

func TestIndicatorInput(t *testing.T) {
	for _, data := range []string{
		"signal auth-limited 123", "signal login 1", "signal logout 9",
		"start proxy-mode-lte 2", "success docker-remove-image 18446744073709551615", "error settings-wifi 7",
	} {
		e, ok := parseEvent(data)
		if !ok || e.phase+" "+e.id+" "+e.token != data {
			t.Errorf("rejected %q", data)
		}
	}
	for _, data := range []string{
		"", "status", "reset", "start setup", "start setup ", "start setup -1",
		"start setup 1\n", "start  setup 1", "start setup 1 extra", "start setup 1\x00",
		"start setup １２", "start setup 123456789012345678901", "start boot 1",
		"signal proxy-enable 1", "error login 1", "start auth-limited 2", "signal up 2",
		"success auto-core 1", "start manual 1", "clear setup 1", "set preview 1",
	} {
		if _, ok := parseEvent(data); ok {
			t.Errorf("accepted %q", data)
		}
	}
}

func TestFlashPriorityAndCoalescing(t *testing.T) {
	var sent []string
	d := display{send: func(line string) error { sent = append(sent, strings.Fields(line)[1]); return nil }}
	start := time.Unix(42, 0)
	d.flash("msg-login", start)
	d.flash("msg-error-docker-pull", start)
	d.flash("msg-success-docker-run", start.Add(time.Second))
	d.flash("msg-auth-limited", start.Add(2*time.Second))
	d.flash("msg-auth-limited", start.Add(6*time.Second))
	d.flash("msg-error-settings-wifi", start.Add(6*time.Second))
	d.flash("msg-logout", start.Add(7*time.Second))
	d.flash("auto-core", start.Add(8*time.Second))
	d.flash("not-in-catalog", start.Add(8*time.Second))
	want := []string{"msg-login", "msg-error-docker-pull", "msg-auth-limited", "msg-logout"}
	if !slices.Equal(sent, want) {
		t.Fatalf("sent %v, want %v", sent, want)
	}
}

func TestTaskOverlapAndExpiry(t *testing.T) {
	var q tasks
	var sent []string
	d := display{send: func(line string) error {
		f := strings.Fields(line)
		if f[0] == "clear" {
			sent = append(sent, line)
		} else {
			sent = append(sent, f[1]+" "+f[3])
		}
		return nil
	}}
	step := func(sec int64, phase, id, token string) {
		now := time.Unix(sec, 0)
		q.update(event{phase, id, token}, now)
		d.activity(q, now)
	}
	step(0, "start", "docker-pull", "1")
	step(1, "start", "docker-pull", "2")
	step(2, "success", "docker-pull", "1") // must not clear the second call
	step(3, "start", "sakura-start", "3")  // newest among equal priorities
	step(4, "start", "settings-wifi", "4")
	step(5, "start", "proxy-select", "5") // lower priority stays hidden
	step(6, "error", "settings-wifi", "4")
	step(7, "success", "proxy-select", "5")
	step(8, "success", "sakura-start", "3")
	step(160, "", "", "")
	step(161, "", "", "") // lost completion must not leave a stale effect
	want := []string{
		"job-docker-pull 160000", "job-docker-pull 160000", "job-sakura-start 160000",
		"job-settings-wifi 160000", "job-proxy-select 159000", "job-sakura-start 156000",
		"job-docker-pull 153000", "clear job-docker-pull",
	}
	if !slices.Equal(sent, want) || len(q) != 0 || d.job != "" {
		t.Fatalf("sent %v, tasks %v, active %q", sent, q, d.job)
	}
}

func TestTaskCapacityAndRetry(t *testing.T) {
	var q tasks
	now := time.Unix(10, 0)
	for i := range 34 {
		q.update(event{"start", "setup", fmt.Sprint(i)}, now)
	}
	if len(q) != 32 {
		t.Fatalf("queue size %d", len(q))
	}
	q.update(event{"start", "setup", "1"}, now.Add(time.Second))
	if len(q) != 32 {
		t.Fatal("same token occupied another slot")
	}
	fail := true
	attempts := 0
	d := display{send: func(string) error {
		attempts++
		if fail {
			return errors.New("test: unavailable")
		}
		return nil
	}}
	d.activity(q, now.Add(time.Second))
	if d.job != "" {
		t.Fatal("failed send cached")
	}
	fail = false
	d.activity(q, now.Add(2*time.Second))
	d.activity(q, now.Add(3*time.Second))
	if d.job != "job-setup" || attempts != 2 {
		t.Fatal("job not retried or duplicate")
	}
	fail = true
	d.activity(q, now.Add(161*time.Second))
	if d.job == "" {
		t.Fatal("failed clear forgotten")
	}
	fail = false
	d.activity(q, now.Add(162*time.Second))
	if d.job != "" || attempts != 4 {
		t.Fatal("clear not retried")
	}
}

func TestModeDedupRenewAndRetry(t *testing.T) {
	var lines []string
	d := display{send: func(line string) error {
		lines = append(lines, line)
		if len(lines) == 1 {
			return errors.New("test: unavailable")
		}
		return nil
	}}
	start := time.Unix(10, 0)
	d.mode("auto-lte", start)
	if d.base != "" {
		t.Fatal("failed write must not suppress retry")
	}
	d.mode("auto-lte", start)
	d.mode("auto-lte", start.Add(time.Minute-time.Millisecond))
	d.mode("auto-lte", start.Add(time.Minute))
	d.mode("auto-wifi", start.Add(time.Minute))
	d.mode("not-in-catalog", start.Add(time.Minute))
	if len(lines) != 4 || lines[0] != "set auto-lte 4 120000 steady 0 100 00FF00" || lines[1] != lines[0] || lines[2] != lines[0] ||
		lines[3] != "set auto-wifi 4 120000 steady 0 100 0000FF" || d.base != "auto-wifi" {
		t.Fatalf("mode writes %q, base %q", lines, d.base)
	}
}
