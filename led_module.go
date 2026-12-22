package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"jz02-console/internal/indicator"
)

const (
	ledModulePath = "/modules/led"
	ledCSRF       = "jz02-led-csrf-v1"
)

var ledPage = template.Must(template.ParseFS(ui, "ui/led.html", "ui/shell.html"))
var ledHex = regexp.MustCompile("^[0-9A-Fa-f]{6}$")

type ledMode struct {
	Key, Label        string
	Min, Max, Default int
}

// A period covers the whole animation, including the return to the first color.
var ledModes = []ledMode{
	{"steady", "常亮", 0, 0, 0},
	{"slow", "慢闪烁", 800, 10000, 2000},
	{"fast", "快闪烁", 200, 799, 400},
	{"breathe", "呼吸", 1000, 30000, 4000},
	{"gradient", "多色渐变", 1500, 60000, 9000},
	{"off", "熄灭", 0, 0, 0},
}

type ledSetting struct {
	Source     string   `json:"source"`
	Remaining  int64    `json:"remaining_ms"`
	Effect     string   `json:"effect"`
	Period     int      `json:"period_ms"`
	Brightness int      `json:"brightness"`
	Colors     []string `json:"colors"`
}

func (s ledSetting) Mode() ledMode {
	for _, mode := range ledModes {
		if mode.Key == s.Effect {
			return mode
		}
	}
	return ledMode{}
}

func (s ledSetting) Origin() string {
	switch s.Source {
	case "default":
		return "设备默认"
	case "manual":
		return "手动设置"
	case "preview":
		return "限时预览"
	}
	if p, ok := indicator.Find(s.Source); ok {
		return p.Label
	}
	return "事件 · " + s.Source
}

// Neither a renewable lease nor the fail-safe limit on an operation is
// an estimate of how long the user will see the effect.
func (s ledSetting) Countdown() int64 {
	if p, ok := indicator.Find(s.Source); ok && p.Duration == 0 {
		return 0
	}
	return s.Remaining
}

func currentModes() []indicator.Preset {
	data, err := os.ReadFile(indicator.ModesPath)
	if err != nil {
		return nil
	}
	var modes []indicator.Preset
	for _, id := range strings.Fields(string(data)) {
		if p, ok := indicator.Find(id); ok && strings.HasPrefix(id, "auto-") {
			modes = append(modes, p)
		}
	}
	return modes
}

func (s ledSetting) valid() bool {
	mode := s.Mode()
	if mode.Key == "" || s.Period < mode.Min || s.Period > mode.Max || s.Brightness < 1 || s.Brightness > 100 {
		return false
	}
	if s.Effect == "gradient" {
		if len(s.Colors) < 2 || len(s.Colors) > 8 {
			return false
		}
	} else if len(s.Colors) != 1 {
		return false
	}
	for _, c := range s.Colors {
		if !ledHex.MatchString(c) {
			return false
		}
	}
	return true
}

type ledState struct {
	OK     bool        `json:"ok"`
	Active ledSetting  `json:"active"`
	Manual *ledSetting `json:"manual"`
}

type ledView struct {
	State               ledState
	Draft               ledSetting
	AutoModes           []indicator.Preset
	Legend              []indicator.Section
	Modes               []ledMode
	CSRF, Error, Notice string
}

func (ledView) Navigation() SiteNavigation {
	return moduleNavigation("led")
}

type ledModule struct {
	call func(context.Context, string) (ledState, error)
}

func (m ledModule) module() Module {
	return Module{ID: "led", Title: "指示灯", Description: "查看自动指示规则，调节颜色、亮度和节奏，限时预览灯效。",
		Get: m.get, Post: m.post, MaxPostBytes: 2048}
}

func init() {
	registeredModules = append(registeredModules, ledModule{call: ledClient("/run/jz02-led.sock")}.module())
}

// SOCK_SEQPACKET preserves the command boundary. Never retry an ambiguous write.
func ledClient(socket string) func(context.Context, string) (ledState, error) {
	return func(ctx context.Context, command string) (ledState, error) {
		var state ledState
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unixpacket", socket)
		if err != nil {
			return state, err
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			return state, err
		}
		n, err := conn.Write([]byte(command))
		if err != nil {
			return state, err
		}
		if n != len(command) {
			return state, io.ErrShortWrite
		}
		var packet [4097]byte
		n, err = conn.Read(packet[:])
		if err != nil {
			return state, err
		}
		if n == len(packet) {
			return state, errors.New("oversized LED response")
		}
		if err = json.Unmarshal(packet[:n], &state); err != nil {
			return state, err
		}
		if state.OK && (!state.Active.valid() || state.Active.Source == "" || state.Manual != nil && !state.Manual.valid()) {
			return ledState{}, errors.New("invalid LED state")
		}
		return state, nil
	}
}

func (m ledModule) render(w http.ResponseWriter, r *http.Request, status int, message string, draft *ledSetting) {
	state, err := m.call(r.Context(), "status")
	if err != nil || !state.OK {
		state = ledState{}
		if message == "" {
			status, message = http.StatusServiceUnavailable, "无法读取指示灯状态，请刷新重试或检查 jz02-led.socket。"
		}
	}
	view := ledView{State: state, CSRF: sessionFormToken(r, ledCSRF), Modes: ledModes, Error: message}
	if state.OK {
		view.AutoModes, view.Legend = currentModes(), indicator.Sections
		view.Draft = state.Active
		if len(view.AutoModes) > 0 && (strings.HasPrefix(state.Active.Source, "msg-") || strings.HasPrefix(state.Active.Source, "job-")) {
			p := view.AutoModes[0]
			view.Draft = ledSetting{Effect: p.Effect, Period: p.Period, Brightness: 100, Colors: p.Colors()}
		}
		if state.Manual != nil && state.Active.Source != "preview" {
			view.Draft = *state.Manual
		}
		if draft != nil {
			view.Draft = *draft
		}
		if message == "" {
			switch r.URL.Query().Get("result") {
			case "apply":
				if state.Active.Source == "manual" {
					view.Notice = "已应用灯效。重启设备或灯控服务后恢复默认。"
				} else if state.Manual != nil {
					view.Notice = "已设置手动灯效，当前由优先级更高的事件控制。"
				}
			case "reset":
				if state.Manual == nil && state.Active.Source != "preview" {
					view.Notice = "已清除手动设置和预览。"
				}
			case "preview":
				if state.Active.Source != "preview" {
					view.Notice = "预览未生效或已结束，请查看当前状态。"
				}
			}
		}
	}
	name := "led.html"
	if r.Method == http.MethodGet && r.URL.Query().Get("part") == "live" && state.OK {
		name = "led-live"
	}
	var page bytes.Buffer
	if err := ledPage.ExecuteTemplate(&page, name, view); err != nil {
		http.Error(w, "暂时无法显示指示灯页面。", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

func (m ledModule) get(w http.ResponseWriter, r *http.Request) {
	m.render(w, r, http.StatusOK, "", nil)
}

// Web users cannot supply a source, priority or duration. Those belong to the
// trusted event producers and the two fixed overrides below.
func ledCommand(f url.Values) (string, *ledSetting, error) {
	invalid := errors.New("请检查灯效、颜色数量、亮度和周期。")
	for k, values := range f {
		switch k {
		case "color":
			continue
		case "csrf", "action", "confirm", "effect", "period_ms", "brightness":
			if len(values) != 1 {
				return "", nil, invalid
			}
		default:
			return "", nil, invalid
		}
	}
	action := f.Get("action")
	if (action == "apply" || action == "reset") && f.Get("confirm") != "1" {
		return "", nil, errors.New("请先确认本次操作。")
	}
	if action == "reset" && len(f) == 3 {
		return "reset", nil, nil
	}
	prefix := "set manual 10 0"
	if action == "preview" {
		prefix = "set preview 200 10000"
	} else if action != "apply" {
		return "", nil, invalid
	}
	s := ledSetting{Effect: f.Get("effect")}
	if s.Effect == "off" {
		if f.Has("brightness") || f.Has("period_ms") || f.Has("color") {
			return "", nil, invalid
		}
		s.Brightness, s.Colors = 100, []string{"000000"}
	} else {
		var err error
		s.Period, err = strconv.Atoi(f.Get("period_ms"))
		if err != nil {
			return "", nil, invalid
		}
		s.Brightness, err = strconv.Atoi(f.Get("brightness"))
		if err != nil {
			return "", nil, invalid
		}
		for _, color := range f["color"] {
			if !strings.HasPrefix(color, "#") {
				return "", nil, invalid
			}
			s.Colors = append(s.Colors, strings.ToUpper(color[1:]))
		}
		if !s.valid() {
			return "", nil, invalid
		}
	}
	return fmt.Sprintf("%s %s %d %d %s", prefix, s.Effect, s.Period, s.Brightness, strings.Join(s.Colors, " ")), &s, nil
}

func (m ledModule) post(w http.ResponseWriter, r *http.Request) {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		m.render(w, r, http.StatusBadRequest, "表单格式无效。", nil)
		return
	}
	f, token := r.PostForm, sessionFormToken(r, ledCSRF)
	if token == "" || len(f["csrf"]) != 1 || !hmac.Equal([]byte(token), []byte(f.Get("csrf"))) {
		m.render(w, r, http.StatusForbidden, "页面凭据已失效，请刷新重试。", nil)
		return
	}
	cmd, draft, err := ledCommand(f)
	if err != nil {
		m.render(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	state, err := m.call(r.Context(), cmd)
	if err != nil {
		m.render(w, r, http.StatusServiceUnavailable, "未收到有效的操作结果，请刷新确认灯效。", draft)
		return
	}
	if !state.OK {
		m.render(w, r, http.StatusConflict, "灯控服务未接受此次操作，请检查状态后重试。", draft)
		return
	}
	http.Redirect(w, r, ledModulePath+"?result="+f.Get("action"), http.StatusSeeOther)
}
