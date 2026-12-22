package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

type sample struct {
	ControllerChanged bool
	Route             string
	RouteKnown        bool
	WiFi              string
	Units             map[string]string
	ProxyMode         string
	ProxyEnabled      bool
	LanPhase          string
	Switching         bool
	Memory            int
	Disk              int
}

const (
	systemdBus  = "org.freedesktop.systemd1"
	systemdPath = "/org/freedesktop/systemd1"
	nmBus       = "org.freedesktop.NetworkManager"
	nmPath      = "/org/freedesktop/NetworkManager"
	properties  = "org.freedesktop.DBus.Properties"
)

var probeServices = []string{
	"jz02-console.service", "NetworkManager.service", "ModemManager.service",
	"jz02-mihomo.service", "jz02-mihomo-lan.service", "jz02-relay.service",
	"jz02-relay-lan.service", "jz02-frpc.service", "docker.service", "ssh.service",
	"jz02-config-recover.service", "jz02-proxy-reconcile.service", "jz02-led.service",
}

// systemd Manager.ListUnitsByPatterns returns a(ssssssouso).
type unitRow struct {
	Name, Description, Load, Active, Sub, Following string
	Path                                            dbus.ObjectPath
	Job                                             uint32
	JobType                                         string
	JobPath                                         dbus.ObjectPath
}

func unitStates(rows []unitRow) map[string]string {
	out := make(map[string]string, len(rows))
	for _, u := range rows {
		if !slices.Contains(probeServices, u.Name) || u.Load == "not-found" {
			continue
		}
		state := u.Active
		if u.Sub == "auto-restart" {
			state = u.Sub
		}
		out[strings.TrimSuffix(u.Name, ".service")] = state
	}
	return out
}

func wirelessMode(ctx context.Context, bus *dbus.Conn) string {
	var dev dbus.ObjectPath
	if bus.Object(nmBus, nmPath).CallWithContext(ctx, nmBus+".GetDeviceByIpIface",
		dbus.FlagNoAutoStart, "wlan0").Store(&dev) != nil || !dev.IsValid() {
		return ""
	}
	var mode dbus.Variant
	if bus.Object(nmBus, dev).CallWithContext(ctx, properties+".Get", dbus.FlagNoAutoStart,
		nmBus+".Device.Wireless", "Mode").Store(&mode) != nil {
		return ""
	}
	switch mode.Value() {
	case uint32(2):
		return "sta"
	case uint32(3):
		return "ap"
	}
	return ""
}

func wlanIPv4() []netip.Addr {
	wlan, err := net.InterfaceByName("wlan0")
	if err != nil || wlan.Flags&net.FlagUp == 0 || wlan.Flags&net.FlagRunning == 0 {
		return nil
	}
	var result []netip.Addr
	addrs, _ := wlan.Addrs()
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err == nil && p.Addr().Is4() && p.Addr().IsGlobalUnicast() {
			result = append(result, p.Addr())
		}
	}
	return result
}

func readProbeJSON(path string, dst any) error {
	// The relay's runtime directory belongs to its own unprivileged user.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return os.ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(b) > 8192 {
		return os.ErrInvalid
	}
	return json.Unmarshal(b, dst)
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func (s *sample) readLocal(root string, ips []netip.Addr) {
	proxy := root + "/var/lib/jz02-proxy/"
	var mode struct{ Mode string }
	err := readProbeJSON(proxy+"mode.json", &mode)
	switch {
	case os.IsNotExist(err):
		s.ProxyMode = "lte"
	case err == nil && (mode.Mode == "lte" || mode.Mode == "lan"):
		s.ProxyMode = mode.Mode
	}
	s.ProxyEnabled = regular(proxy + "enabled")
	s.Switching = regular(proxy+".lan-transaction") || regular(root+"/etc/jz02-console/.wifi-transaction")
	var lan struct{ Phase, Address string }
	if readProbeJSON(root+"/run/jz02-relay-lan/status.json", &lan) == nil {
		switch lan.Phase {
		case "waiting", "error":
			s.LanPhase = lan.Phase
		case "listening":
			s.LanPhase = "waiting"
			ip, err := netip.ParseAddr(lan.Address)
			if err == nil && ip.Is4() && ip.IsPrivate() && slices.Contains(ips, ip) {
				s.LanPhase = "listening"
			}
		}
	}
}

// Keep route selection and percentage rounding in sync with snapshot.go.
func probeRoute(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "Iface") {
		return "", false
	}
	best := uint64(1) << 32
	name := ""
	for line := range strings.SplitSeq(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		_, g := strconv.ParseUint(f[2], 16, 32)
		flags, a := strconv.ParseUint(f[3], 16, 32)
		metric, m := strconv.ParseUint(f[6], 10, 32)
		if g == nil && a == nil && m == nil && flags&1 != 0 && metric < best {
			best, name = metric, f[0]
		}
	}
	return name, true
}

func probeMemory(raw string) int {
	var total, available uint64
	var found bool
	for line := range strings.SplitSeq(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total, _ = strconv.ParseUint(f[1], 10, 64)
		case "MemAvailable:":
			var err error
			available, err = strconv.ParseUint(f[1], 10, 64)
			found = err == nil
		}
		if total > 0 && found {
			if available <= total {
				return int(100 * (total - available) / total)
			}
			break
		}
	}
	return -1
}

func probeDisk(blocks, free, available uint64) int {
	if blocks == 0 || free > blocks || available > free {
		return -1
	}
	used := blocks - free
	if usable := used + available; usable != 0 {
		return int((100*used + usable - 1) / usable)
	}
	return -1
}

func collectProbe(ctx context.Context, bus *dbus.Conn) sample {
	s := sample{Disk: -1}
	route, _ := os.ReadFile("/proc/net/route")
	s.Route, s.RouteKnown = probeRoute(string(route))
	mem, _ := os.ReadFile("/proc/meminfo")
	s.Memory = probeMemory(string(mem))
	var stat syscall.Statfs_t
	if syscall.Statfs("/", &stat) == nil {
		s.Disk = probeDisk(stat.Blocks, stat.Bfree, uint64(stat.Bavail))
	}
	ips := wlanIPv4()
	s.readLocal("", ips)
	if bus != nil {
		ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		// ListUnitsByNames loads absent optional units and can trigger
		// PropertiesChanged on every read. Query the loaded set only.
		var rows []unitRow
		if bus.Object(systemdBus, systemdPath).CallWithContext(ctx,
			systemdBus+".Manager.ListUnitsByPatterns", dbus.FlagNoAutoStart, []string{}, probeServices).Store(&rows) == nil {
			s.Units = unitStates(rows)
			for _, unit := range probeServices {
				name := strings.TrimSuffix(unit, ".service")
				if s.Units[name] == "" {
					s.Units[name] = "inactive"
				}
			}
		}
		if len(ips) > 0 {
			s.WiFi = wirelessMode(ctx, bus)
		}
	}
	return s
}

var watchedUnitPaths = func() map[dbus.ObjectPath]bool {
	result := map[dbus.ObjectPath]bool{}
	escape := strings.NewReplacer("-", "_2d", ".", "_2e")
	for _, name := range probeServices {
		result[dbus.ObjectPath(systemdPath+"/unit/"+escape.Replace(name))] = true
	}
	return result
}()

func probeChanged(sig *dbus.Signal) bool {
	if sig == nil || sig.Name != properties+".PropertiesChanged" || len(sig.Body) != 3 {
		return false
	}
	iface, _ := sig.Body[0].(string)
	changed, _ := sig.Body[1].(map[string]dbus.Variant)
	invalidated, _ := sig.Body[2].([]string)
	var keys []string
	switch iface {
	case systemdBus + ".Unit":
		if !watchedUnitPaths[sig.Path] {
			return false
		}
		keys = []string{"ActiveState", "SubState"}
	case nmBus:
		keys = []string{"State", "ActiveConnections", "PrimaryConnection"}
	case nmBus + ".Device":
		keys = []string{"State", "Ip4Config", "ActiveConnection"}
	case nmBus + ".Device.Wireless":
		keys = []string{"Mode", "ActiveAccessPoint"}
	case nmBus + ".IP4Config":
		keys = []string{"AddressData", "Gateway", "RouteData"}
	default:
		return false
	}
	for _, k := range keys {
		if _, ok := changed[k]; ok || slices.Contains(invalidated, k) {
			return true
		}
	}
	return false
}

func connectProbe(ctx context.Context) (*dbus.Conn, <-chan *dbus.Signal) {
	bus, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return nil, nil
	}
	events := make(chan *dbus.Signal, 32)
	bus.Signal(events)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Match only state-bearing interfaces. In particular ignore scans and
	// access-point strength updates, which can arrive every few seconds.
	for path := range watchedUnitPaths {
		_ = bus.AddMatchSignalContext(ctx, dbus.WithMatchSender(systemdBus),
			dbus.WithMatchObjectPath(path), dbus.WithMatchInterface(properties),
			dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, systemdBus+".Unit"))
	}
	for _, iface := range []string{nmBus, nmBus + ".Device", nmBus + ".Device.Wireless", nmBus + ".IP4Config"} {
		_ = bus.AddMatchSignalContext(ctx, dbus.WithMatchSender(nmBus),
			dbus.WithMatchInterface(properties), dbus.WithMatchMember("PropertiesChanged"),
			dbus.WithMatchArg(0, iface))
	}
	bus.Object(systemdBus, systemdPath).CallWithContext(ctx, systemdBus+".Manager.Subscribe", dbus.FlagNoAutoStart)
	return bus, events
}

func observe(ctx context.Context, refresh <-chan struct{}, output chan<- sample) {
	var bus *dbus.Conn
	var signals <-chan *dbus.Signal
	defer func() {
		if bus != nil {
			bus.Close()
		}
	}()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var pending <-chan time.Time
	var controllerChanged bool
	for ctx.Err() == nil {
		if bus == nil || !bus.Connected() {
			bus, signals = connectProbe(ctx)
		}
		s := collectProbe(ctx, bus)
		s.ControllerChanged = controllerChanged
		controllerChanged = false
		select {
		case <-ctx.Done():
			return
		case output <- s:
		}
		pending = nil
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-refresh:
				if !ok {
					refresh = nil
					continue
				}
				break wait
			case <-ticker.C:
				break wait
			case <-pending:
				break wait
			case sig, ok := <-signals:
				if !ok {
					signals = nil
					break wait
				}
				// Coalesce bursts without starving refresh on a busy machine.
				if probeChanged(sig) {
					if sig.Path == systemdPath+"/unit/jz02_2dled_2eservice" {
						controllerChanged = true
					}
					if pending == nil {
						pending = time.After(250 * time.Millisecond)
					}
				}
			}
		}
	}
}
