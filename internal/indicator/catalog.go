// Package indicator defines the shared vocabulary for the console, the observer
// and the on-device legend. Only this catalogue can supply LED command fields.
package indicator

import "strings"

const NotifyPath = "/run/jz02-indicators/notify.sock"
const ModesPath = "/run/jz02-indicators/modes"

const (
	red    = "FF0000"
	green  = "00FF00"
	blue   = "0000FF"
	yellow = "FFFF00"
	cyan   = "00FFFF"
	purple = "FF00FF"
	white  = "FFFFFF"
)

type Preset struct {
	Source, Label      string
	Priority, Duration int // milliseconds, zero denotes a renewable state
	Effect             string
	Period             int
	RGB                string
}

func (p Preset) Colors() []string { return strings.Split(p.RGB, " ") }
func (p Preset) ColorName() string {
	names := map[string]string{red: "红", green: "绿", blue: "蓝", yellow: "黄", cyan: "青", purple: "紫", white: "白"}
	colors := p.Colors()
	for i, c := range colors {
		colors[i] = names[c]
	}
	return strings.Join(colors, " → ")
}
func (p Preset) Rhythm() string {
	switch p.Effect {
	case "steady":
		return "常亮"
	case "slow":
		return "慢闪"
	case "fast":
		return "快闪"
	case "breathe":
		return "呼吸"
	case "gradient":
		return "渐变"
	}
	return ""
}

type Section struct {
	Title string
	Items []Preset
}

// Stable modes use full-scale channels, with no PWM. The observer selects one
// mode, so unrelated background services cannot permanently hide the uplink.
var Sections = []Section{
	{"联网与热点", []Preset{
		{"auto-lte", "蜂窝默认出口", 4, 0, "steady", 0, green},
		{"auto-wifi", "Wi-Fi 默认出口", 4, 0, "steady", 0, blue},
		{"auto-other", "其他 IPv4 默认出口", 4, 0, "steady", 0, white},
		{"auto-hotspot", "热点已开，无默认出口", 4, 0, "steady", 0, yellow},
		{"auto-local", "已连 Wi-Fi，仅本地网络", 4, 0, "slow", 2400, blue},
		{"auto-offline", "等待网络出口", 4, 0, "slow", 2400, yellow},
		{"auto-unknown", "无法读取路由", 4, 0, "slow", 3000, white},
	}},
	{"代理与服务发布", []Preset{
		{"auto-proxy-lte", "蜂窝代理核心运行中", 6, 0, "steady", 0, purple},
		{"auto-proxy-lan", "Wi-Fi 代理核心运行中", 6, 0, "steady", 0, cyan},
		{"auto-proxy-wait", "代理等待出口或核心启动", 7, 0, "slow", 2400, purple},
		{"auto-lan-listen", "局域网发布正在监听", 5, 0, "slow", 3200, cyan},
		{"auto-lan-wait", "局域网发布等待匹配的 Wi-Fi", 7, 0, "slow", 1600, yellow},
		{"auto-relay", "公网转发进程运行中", 5, 0, "slow", 3200, white},
		{"auto-frpc", "SakuraFrp 客户端运行中", 5, 0, "slow", 3200, green},
		{"auto-both", "公网转发和穿透进程均在运行", 5, 0, "slow", 4400, purple},
	}},
	{"持续告警与切换", []Preset{
		{"auto-switch", "正在切换网络配置", 45, 0, "fast", 600, cyan},
		{"auto-memory", "内存占用持续偏高", 155, 0, "slow", 2400, red},
		{"auto-disk", "根分区占用持续偏高", 160, 0, "slow", 1200, red},
		{"auto-lan-error", "局域网发布监听失败", 165, 0, "fast", 700, red},
		{"auto-service", "受监测服务异常", 170, 0, "fast", 500, red},
		{"auto-core", "管理台或网络管理服务异常", 180, 0, "fast", 300, red},
	}},
	{"短时事件", []Preset{
		{"job-boot", "指示服务启动", 20, 3000, "gradient", 3000, blue + " " + cyan + " " + green},
		{"msg-login", "登录管理台", 30, 1200, "fast", 400, cyan},
		{"msg-logout", "退出管理台", 30, 1000, "fast", 500, white},
		{"msg-auth-limited", "验证请求受限", 140, 5000, "fast", 500, yellow},
		{"msg-up", "已取得或切换默认出口", 32, 2400, "breathe", 2400, green},
		{"msg-down", "失去默认出口", 85, 3000, "fast", 500, yellow},
		{"msg-online", "受监测服务已启动", 28, 1500, "fast", 500, blue},
		{"msg-stopped", "受监测服务已停止", 28, 1500, "fast", 500, purple},
		{"msg-recovered", "持续告警已解除", 90, 2400, "breathe", 2400, cyan},
		{"msg-success", "操作已确认成功", 80, 1500, "fast", 500, green},
		{"msg-error", "操作失败或结果未确认", 130, 4000, "fast", 400, red},
	}},
}

type operation struct {
	preset  Preset
	actions string
}

// IDs are produced after request validation. Related actions deliberately share
// a visual cue, and the precise action is retained in the controller source.
var operations = []operation{
	{Preset{"", "初始化、管理员与 SSH 配置", 50, 0, "breathe", 2400, white}, "setup settings-admin settings-ssh"},
	{Preset{"", "热点配置与上网方式切换", 60, 0, "gradient", 3000, green + " " + blue}, "settings-wifi uplink-lte uplink-lan proxy-mode-lte proxy-mode-lan"},
	{Preset{"", "导入或更新代理配置", 50, 0, "breathe", 2400, purple}, "proxy-stage proxy-refresh"},
	{Preset{"", "管理代理、规则与节点", 50, 0, "fast", 600, purple}, "proxy-apply proxy-activate proxy-delete proxy-discard proxy-edit-rules proxy-enable proxy-disable proxy-select"},
	{Preset{"", "配置或启停 SakuraFrp", 50, 0, "breathe", 2200, blue}, "sakura-save sakura-clear sakura-start sakura-stop sakura-enable sakura-disable"},
	{Preset{"", "配置公网访问与转发", 50, 0, "fast", 600, white}, "relay-setup relay-clear relay-start relay-stop relay-enable relay-disable relay-add relay-edit relay-remove"},
	{Preset{"", "局域网发布与服务映射", 50, 0, "fast", 400, blue}, "lan-add lan-edit lan-remove lan-clear lan-start lan-stop lan-enable lan-disable map-add map-edit map-remove"},
	{Preset{"", "拉取或导入 Docker 镜像", 50, 0, "slow", 1200, cyan}, "docker-pull docker-import"},
	{Preset{"", "管理 Docker 容器与镜像", 50, 0, "fast", 400, cyan}, "docker-run docker-start docker-stop docker-restart docker-remove docker-remove-image"},
}

var catalog = make(map[string]Preset)

func init() {
	for _, s := range Sections {
		for _, p := range s.Items {
			catalog[p.Source] = p
		}
	}
	jobs := Section{Title: "操作进行中"}
	for _, group := range operations {
		jobs.Items = append(jobs.Items, group.preset)
		for _, id := range strings.Fields(group.actions) {
			p := group.preset
			p.Source = "job-" + id
			catalog[p.Source] = p
			for _, phase := range []string{"success", "error"} {
				result := catalog["msg-"+phase]
				result.Label = p.Label + " · " + result.Label
				result.Source = "msg-" + phase + "-" + id
				catalog[result.Source] = result
			}
		}
	}
	Sections = append(Sections, jobs)
}

func Find(source string) (Preset, bool) { p, ok := catalog[source]; return p, ok }

func Allowed(id, phase string) bool {
	switch phase {
	case "signal":
		return id == "login" || id == "logout" || id == "auth-limited"
	case "start", "success", "error":
		p, ok := Find("job-" + id)
		return ok && p.Duration == 0
	}
	return false
}
