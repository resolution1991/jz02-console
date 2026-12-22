package main

import (
	"slices"
	"strings"
	"time"

	"jz02-console/internal/indicator"
)

// Resource alarms require both a sustained crossing and a lower recovery
// threshold. Repeated D-Bus updates don't count as additional elapsed time.
type pressure struct {
	since time.Time
	high  bool
}

func (p *pressure) update(percent int, now time.Time) bool {
	switch {
	case percent < 0:
		p.since = time.Time{}
		return false
	case percent < 90:
		p.since = time.Time{}
		if percent < 85 {
			p.high = false
		}
	case p.since.IsZero():
		p.since = now
	case now.Sub(p.since) >= 30*time.Second:
		p.high = true
	}
	return p.high
}

type policy struct {
	memory, disk pressure
	previous     *sample
	alarm        bool
}

func network(s sample) string {
	switch {
	case !s.RouteKnown:
		return "auto-unknown"
	case strings.HasPrefix(s.Route, "wwan"):
		return "auto-lte"
	case s.Route == "wlan0":
		return "auto-wifi"
	case s.Route != "":
		return "auto-other"
	case s.WiFi == "ap":
		return "auto-hotspot"
	case s.WiFi == "sta":
		return "auto-local"
	default:
		return "auto-offline"
	}
}

func unitFailure(state string) bool { return state == "failed" || state == "auto-restart" }

// Order determines which continuous state is visible. Keep the others for the
// console, without writing addresses, SSIDs or credentials to the runtime file.
func (p *policy) evaluate(s sample, now time.Time) (modes []string, event string) {
	u := s.Units
	add := func(id string) { modes = append(modes, "auto-"+id) }
	if unitFailure(u["jz02-console"]) || unitFailure(u["NetworkManager"]) {
		add("core")
	}
	for name, state := range u {
		if name != "jz02-console" && name != "NetworkManager" && name != "jz02-led" && unitFailure(state) {
			add("service")
			break
		}
	}
	lan := u["jz02-relay-lan"] == "active"
	if lan && s.LanPhase == "error" {
		add("lan-error")
	}
	if p.disk.update(s.Disk, now) {
		add("disk")
	}
	if p.memory.update(s.Memory, now) {
		add("memory")
	}
	alarm := len(modes) > 0
	if s.Switching {
		add("switch")
	}
	if lan && s.LanPhase == "waiting" {
		add("lan-wait")
	}
	netMode := network(s)
	switch {
	case s.ProxyMode == "lte" && u["jz02-mihomo"] == "active" && netMode == "auto-lte":
		add("proxy-lte")
	case s.ProxyMode == "lan" && u["jz02-mihomo-lan"] == "active" && netMode == "auto-wifi":
		add("proxy-lan")
	case s.ProxyEnabled && s.RouteKnown && s.ProxyMode != "" && u != nil:
		add("proxy-wait")
	}
	if lan && s.LanPhase == "listening" {
		add("lan-listen")
	}
	// A disconnected host must never look like a working public tunnel.
	if s.Route == "" || !s.RouteKnown {
		modes = append(modes, netMode)
	}
	relay, frpc := u["jz02-relay"] == "active", u["jz02-frpc"] == "active"
	switch {
	case relay && frpc:
		add("both")
	case relay:
		add("relay")
	case frpc:
		add("frpc")
	}
	if s.Route != "" && s.RouteKnown {
		modes = append(modes, netMode)
	}

	if last := p.previous; last != nil {
		switch {
		case p.alarm && !alarm && u != nil && s.Disk >= 0 && s.Memory >= 0:
			event = "msg-recovered"
		case s.RouteKnown && last.RouteKnown && s.Route != last.Route:
			event = "msg-up"
			if s.Route == "" {
				event = "msg-down"
			}
		default:
			for _, name := range []string{"jz02-mihomo", "jz02-mihomo-lan", "jz02-relay", "jz02-relay-lan", "jz02-frpc", "docker", "ssh", "ModemManager"} {
				if u[name] == "active" && last.Units[name] != "" && last.Units[name] != "active" {
					event = "msg-online"
					break
				}
				if u[name] == "inactive" && last.Units[name] == "active" {
					event = "msg-stopped"
					break
				}
			}
		}
	}
	p.previous = &s
	if alarm || u != nil && s.Disk >= 0 && s.Memory >= 0 {
		p.alarm = alarm
	}
	return
}

type event struct{ phase, id, token string }

func parseEvent(data string) (event, bool) {
	fields := strings.Split(data, " ")
	if len(fields) != 3 || !indicator.Allowed(fields[1], fields[0]) || len(fields[2]) == 0 || len(fields[2]) > 20 || strings.Trim(fields[2], "0123456789") != "" {
		return event{}, false
	}
	return event{fields[0], fields[1], fields[2]}, true
}

type task struct {
	id, token string
	end       time.Time
}

type tasks []task

func (q *tasks) update(e event, now time.Time) {
	*q = slices.DeleteFunc(*q, func(t task) bool {
		return !t.end.After(now) || (t.id == e.id && t.token == e.token)
	})
	if e.phase == "start" && len(*q) < 32 {
		*q = append(*q, task{e.id, e.token, now.Add(160 * time.Second)})
	}
}

func (q tasks) top(now time.Time) (best indicator.Preset, end time.Time) {
	for _, t := range q {
		next, ok := indicator.Find("job-" + t.id)
		if ok && now.Before(t.end) && next.Priority >= best.Priority {
			best, end = next, t.end
		}
	}
	return
}
