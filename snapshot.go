package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Snapshot struct {
	Hostname, Kernel, OS, Uptime, SampleTime string
	DefaultInterface, DefaultGateway         string
	IPv4Forwarding, IPv6Forwarding           string
	RouteKnown, InterfacesKnown              bool
	ManagementEntries                        []managementEntry
	Findings                                 []deviceFinding
	Metrics                                  []Metric
	Interfaces                               []InterfaceRow
	Services                                 []ServiceRow
	FailedCount                              int
	Notes                                    []string
}

type Metric struct {
	Label, Value, Detail string
	Reading, Total, Unit string
	Percent              int
}

type InterfaceRow struct {
	Name, Role, Address, Status string
	Addresses                   []string
}

type managementEntry struct {
	Interface, Role, URL string
}

type deviceFinding struct {
	Title, Detail, Target, Action string
}

func (s Snapshot) RunningCount() int {
	return len(s.Services) - s.FailedCount
}

func overviewFindings(s Snapshot) []deviceFinding {
	var findings []deviceFinding
	if !s.RouteKnown {
		findings = append(findings, deviceFinding{"默认路由无法读取", "当前采样未取得主机的 IPv4 路由信息。", "/network#route", "查看网络"})
	} else if s.DefaultInterface == "" {
		findings = append(findings, deviceFinding{"未发现默认 IPv4 出口", "请核对上行接口是否启用并已分配地址。", "/network#interfaces", "检查接口"})
	}
	var missing []string
	for _, metric := range s.Metrics {
		if metric.Reading == "—" {
			missing = append(missing, metric.Label)
		}
		if metric.Percent >= 90 {
			findings = append(findings, deviceFinding{
				fmt.Sprintf("%s已用 %d%%", metric.Label, metric.Percent), metric.Detail, "#resources", "核对容量",
			})
		}
	}
	if len(missing) > 0 {
		findings = append(findings, deviceFinding{"部分资源读数不可用", strings.Join(missing, "、"), "#resources", "查看读数"})
	}
	return findings
}

type ServiceRow struct {
	Name, Description, Status string
	Healthy                   bool
}

// Each page has its own cache so a slow systemd query never holds up other pages.
// A cache is populated by a page request, never by a timer.
var pageSnapshots = map[string]*sampleCache[Snapshot]{
	"overview": {},
	"network":  {},
	"services": {},
}

func collectSnapshot(page string) Snapshot {
	cache := pageSnapshots[page]
	if cache == nil {
		return Snapshot{FailedCount: -1}
	}
	ttl := 3 * time.Second
	if page == "services" {
		ttl = 8 * time.Second
	}
	return cache.read(ttl, func() Snapshot { return readSnapshot(page) })
}

func readSnapshot(page string) Snapshot {
	snapshot := Snapshot{FailedCount: -1}
	if page == "overview" {
		hostname, _ := os.Hostname()
		snapshot.Hostname = orDash(hostname)
		snapshot.Kernel = orDash(readValue("/proc/sys/kernel/osrelease"))
		snapshot.OS = osDescription()
		snapshot.Uptime = uptime()
		snapshot.Metrics = []Metric{cpuLoad(), memoryUsage(), storageUsage(), cpuTemperature()}
	}
	if page == "overview" || page == "network" {
		snapshot.DefaultInterface, snapshot.DefaultGateway, snapshot.RouteKnown = defaultIPv4Route()
	}
	if page == "overview" {
		snapshot.Findings = overviewFindings(snapshot)
	}
	if page == "network" {
		snapshot.Interfaces, snapshot.InterfacesKnown = networkInterfaces()
		switch {
		case !snapshot.RouteKnown:
			snapshot.Notes = append(snapshot.Notes, "默认 IPv4 路由暂时不可读")
		case snapshot.DefaultInterface == "":
			snapshot.Notes = append(snapshot.Notes, "未发现 IPv4 默认路由")
		default:
			snapshot.Notes = append(snapshot.Notes, "默认 IPv4 出口 "+snapshot.DefaultInterface+"，网关 "+snapshot.DefaultGateway)
		}
		snapshot.IPv4Forwarding = forwardingState("/proc/sys/net/ipv4/ip_forward")
		snapshot.IPv6Forwarding = forwardingState("/proc/sys/net/ipv6/conf/all/forwarding")
		snapshot.Notes = append(snapshot.Notes, "IPv4 转发"+snapshot.IPv4Forwarding, "IPv6 转发"+snapshot.IPv6Forwarding)
	}
	if page == "services" {
		snapshot.Services, snapshot.FailedCount = readServiceStates()
	}
	snapshot.SampleTime = time.Now().Format("2006-01-02 15:04:05 MST")
	return snapshot
}

func readValue(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func orDash(value string) string {
	if value == "" {
		return "—"
	}
	return value
}

func osDescription() string {
	for _, line := range strings.Split(readValue("/etc/os-release"), "\n") {
		if value, found := strings.CutPrefix(line, "PRETTY_NAME="); found {
			if decoded, err := strconv.Unquote(value); err == nil {
				return decoded
			}
			return orDash(strings.Trim(value, "\"'"))
		}
	}
	return runtime.GOOS
}

func uptime() string {
	fields := strings.Fields(readValue("/proc/uptime"))
	if len(fields) == 0 {
		return "—"
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return "—"
	}
	minutes := int64(seconds) / 60
	days, hours := minutes/1440, minutes/60%24
	if days > 0 {
		return fmt.Sprintf("%d 天 %d 小时 %d 分", days, hours, minutes%60)
	}
	return fmt.Sprintf("%d 小时 %d 分", hours, minutes%60)
}

func cpuLoad() Metric {
	metric := Metric{Label: "CPU 负载", Value: "—", Reading: "—", Detail: "1 分钟平均负载", Percent: -1}
	fields := strings.Fields(readValue("/proc/loadavg"))
	if len(fields) >= 3 {
		metric.Reading, metric.Value = fields[0], fields[0]
		metric.Detail = fmt.Sprintf("5 分 %s · 15 分 %s", fields[1], fields[2])
	}
	return metric
}

func memoryUsage() Metric {
	metric := Metric{Label: "内存", Value: "—", Reading: "—", Unit: "MiB", Detail: "已用 / Linux 可管理", Percent: -1}
	var total, available uint64
	var hasAvailable bool
	for _, line := range strings.Split(readValue("/proc/meminfo"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total, _ = strconv.ParseUint(fields[1], 10, 64)
		case "MemAvailable:":
			var err error
			available, err = strconv.ParseUint(fields[1], 10, 64)
			hasAvailable = err == nil
		}
	}
	if total != 0 && hasAvailable && available <= total {
		used := total - available
		metric.Reading = fmt.Sprintf("%.0f", float64(used)/1024)
		metric.Total = fmt.Sprintf("%.0f", float64(total)/1024)
		metric.Value = metric.Reading + " / " + metric.Total + " " + metric.Unit
		metric.Detail = fmt.Sprintf("可用 %.0f MiB", float64(available)/1024)
		metric.Percent = int(100 * used / total)
	}
	return metric
}

func storageUsage() Metric {
	metric := Metric{Label: "根分区", Value: "—", Reading: "—", Unit: "GiB", Detail: "已用 / 文件系统容量", Percent: -1}
	var stat syscall.Statfs_t
	if syscall.Statfs("/", &stat) == nil && stat.Blocks > 0 && stat.Bfree <= stat.Blocks {
		used, available := stat.Blocks-stat.Bfree, uint64(stat.Bavail)
		const gibibyte = 1 << 30
		metric.Reading = fmt.Sprintf("%.2f", float64(used)*float64(stat.Bsize)/gibibyte)
		metric.Total = fmt.Sprintf("%.2f", float64(stat.Blocks)*float64(stat.Bsize)/gibibyte)
		metric.Value = metric.Reading + " / " + metric.Total + " " + metric.Unit
		metric.Detail = fmt.Sprintf("可用 %.2f GiB", float64(available)*float64(stat.Bsize)/gibibyte)
		if usable := used + available; usable != 0 {
			metric.Percent = int((100*used + usable - 1) / usable)
		}
	}
	return metric
}

func cpuTemperature() Metric {
	metric := Metric{Label: "CPU 温度", Value: "—", Reading: "—", Unit: "°C", Detail: "CPU 温区最高读数", Percent: -1}
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
	var highest int64
	var sampled bool
	for _, zone := range zones {
		if !strings.HasPrefix(readValue(filepath.Join(zone, "type")), "cpu") {
			continue
		}
		value, err := strconv.ParseInt(readValue(filepath.Join(zone, "temp")), 10, 64)
		if err == nil && (!sampled || value > highest) {
			highest, sampled = value, true
		}
	}
	if sampled {
		metric.Reading = fmt.Sprintf("%.1f", float64(highest)/1000)
		metric.Value = metric.Reading + " " + metric.Unit
	}
	return metric
}

var interfaceRoles = map[string]string{
	"wwan0": "LTE 蜂窝", "wlan0": "Wi-Fi", "usb0": "USB RNDIS", "pan0": "蓝牙 PAN",
}

func networkInterfaces() ([]InterfaceRow, bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, false
	}
	var rows []InterfaceRow
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		role := interfaceRoles[iface.Name]
		if role == "" {
			role = "网络接口"
		}
		row := InterfaceRow{Name: iface.Name, Role: role}
		addrs, err := iface.Addrs()
		for _, addr := range addrs {
			if subnet, ok := addr.(*net.IPNet); ok && subnet.IP.To4() != nil {
				row.Addresses = append(row.Addresses, subnet.String())
			}
		}
		row.Address = orDash(strings.Join(row.Addresses, ", "))
		switch {
		case err != nil:
			row.Status = "地址无法读取"
		case iface.Flags&net.FlagUp == 0:
			row.Status = "未启用"
		case iface.Flags&net.FlagRunning == 0:
			row.Status = "等待链路"
		case len(row.Addresses) == 0:
			row.Status = "无 IPv4 地址"
		default:
			row.Status = "链路已就绪"
		}
		rows = append(rows, row)
	}
	return rows, true
}

// Match the actual bound address and port with the addresses seen on each
// interface. Client-side ADB port mappings are known only to the browser.
func managementEntries(interfaces []InterfaceRow, listeners []string) []managementEntry {
	var entries []managementEntry
	for _, row := range interfaces {
		for _, cidr := range row.Addresses {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || !prefix.Addr().IsPrivate() {
				continue
			}
			for _, raw := range listeners {
				listen, err := netip.ParseAddrPort(raw)
				if err == nil && listen.Addr() == prefix.Addr() && listen.Port() != 0 {
					entries = append(entries, managementEntry{row.Name, row.Role, "https://" + listen.String() + "/"})
				}
			}
		}
	}
	return entries
}

func defaultIPv4Route() (string, string, bool) {
	return parseDefaultIPv4Route(readValue("/proc/net/route"))
}

func parseDefaultIPv4Route(table string) (string, string, bool) {
	if !strings.HasPrefix(table, "Iface") {
		return "", "", false
	}
	var bestName, bestGateway string
	bestMetric := uint64(^uint32(0)) + 1
	for _, line := range strings.Split(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, flagsErr := strconv.ParseUint(fields[3], 16, 32)
		gateway, gatewayErr := strconv.ParseUint(fields[2], 16, 32)
		metric, metricErr := strconv.ParseUint(fields[6], 10, 32)
		if flagsErr == nil && gatewayErr == nil && metricErr == nil && flags&1 != 0 && metric < bestMetric {
			var octets [4]byte
			binary.LittleEndian.PutUint32(octets[:], uint32(gateway))
			bestName, bestMetric = fields[0], metric
			bestGateway = net.IP(octets[:]).String()
			if gateway == 0 {
				bestGateway = "直连"
			}
		}
	}
	return bestName, bestGateway, true
}

func forwardingState(path string) string {
	switch readValue(path) {
	case "0":
		return "已关闭"
	case "1":
		return "已开启"
	default:
		return "无法读取"
	}
}

func readServiceStates() ([]ServiceRow, int) {
	if runtime.GOOS != "linux" {
		return nil, -1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", "list-units", "--type=service", "--state=running,failed", "--plain", "--no-legend", "--no-pager", "--full")
	cmd.Env = []string{"LC_ALL=C", "SYSTEMD_COLORS=0", "SYSTEMD_PAGER=cat"}
	output, err := cmd.Output()
	if err != nil {
		return nil, -1
	}
	return parseServiceStates(string(output))
}

func parseServiceStates(output string) ([]ServiceRow, int) {
	failed := 0
	rows := make([]ServiceRow, 0, 24)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.HasSuffix(fields[0], ".service") {
			continue
		}
		row := ServiceRow{Name: fields[0], Description: strings.Join(fields[4:], " ")}
		switch {
		case fields[2] == "failed":
			row.Status = "失败"
			failed++
		case fields[2] == "active" && fields[3] == "running":
			row.Status, row.Healthy = "运行中", true
		default:
			continue
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 && strings.TrimSpace(output) != "" {
		return nil, -1
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Healthy != rows[j].Healthy {
			return !rows[i].Healthy
		}
		return rows[i].Name < rows[j].Name
	})
	return rows, failed
}
