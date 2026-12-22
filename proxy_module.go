package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	proxyModulePath     = "/modules/lte-proxy"
	proxySocketPath     = "/run/jz02-proxy.sock"
	proxyFormLimit      = proxyImportLimit + (48 << 10)
	proxyBrokerReplyMax = 512 << 10
)

var proxyPage = template.Must(template.ParseFS(ui, "ui/proxy.html", "ui/shell.html"))

type proxyProfileSummary struct {
	Meta       proxyMeta `json:"meta"`
	Digest     string    `json:"digest"`
	UpdatedAt  string    `json:"updated_at"`
	Source     string    `json:"source"`
	Name       string    `json:"name"`
	CanRefresh bool      `json:"can_refresh"`
}

func (p proxyProfileSummary) HasProxyGroup() bool {
	return slices.Contains(p.Meta.Groups, proxyDefaultGroup)
}

func (p proxyProfileSummary) FormattedUpdatedAt() string {
	updatedAt, err := time.Parse(time.RFC3339, p.UpdatedAt)
	if err != nil {
		return ""
	}
	return updatedAt.Local().Format("2006-01-02 15:04")
}

type proxyModuleView struct {
	PreviewDraft bool
	Available    bool
	Notice       string
	Error        string
	State        proxyBrokerResponse
	Tab          string
	CSRF         string
}

func (v proxyModuleView) RoutingProfile() *proxyProfileSummary {
	if v.PreviewDraft {
		return v.State.Draft
	}
	return v.State.Active
}

type proxyRulePage struct {
	Rules          []string `json:"rules"`
	Offset         int      `json:"offset"`
	Total          int      `json:"total"`
	ProviderRows   int      `json:"provider_rows"`
	SourceFallback string   `json:"source_fallback"`
	Fallback       string   `json:"fallback"`
	ExtraRules     string   `json:"extra_rules"`
}

type proxyBrokerRequest struct {
	ExpectedActive *string           `json:"expected_active,omitempty"`
	ExpectedDraft  *string           `json:"expected_draft,omitempty"`
	Offset         int               `json:"offset,omitempty"`
	Op             string            `json:"op"`
	YAML           string            `json:"yaml,omitempty"`
	URL            string            `json:"url,omitempty"`
	Options        *proxyFormOptions `json:"options,omitempty"`
	Digest         string            `json:"digest,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	SSID           string            `json:"ssid,omitempty"`
	WiFiPassword   string            `json:"wifi_password,omitempty"`
	Name           string            `json:"name,omitempty"`
	Group          string            `json:"group,omitempty"`
	Node           string            `json:"node,omitempty"`
	Names          []string          `json:"names,omitempty"`
}

type proxyFormOptions struct {
	Fallback      string `json:"fallback"`
	PreferredNode string `json:"preferred_node"`
	ExtraRules    string `json:"extra_rules"`
}

type proxyBrokerResponse struct {
	RulePage      *proxyRulePage        `json:"rule_page,omitempty"`
	OK            bool                  `json:"ok"`
	Error         string                `json:"error"`
	Message       string                `json:"message"`
	Wan           bool                  `json:"wan"`
	Wlan          bool                  `json:"wlan"`
	Ready         bool                  `json:"ready"`
	Enabled       bool                  `json:"desired_enabled"`
	Attached      bool                  `json:"attached"`
	Running       bool                  `json:"running"`
	CanRefresh    bool                  `json:"can_refresh"`
	Mode          string                `json:"mode"`
	RelayUplink   string                `json:"relay_uplink"`
	LANIP         string                `json:"lan_ip"`
	LANPrefix     int                   `json:"lan_prefix"`
	LANSSID       string                `json:"lan_ssid"`
	SavedSSID     string                `json:"saved_ssid"`
	ProxyPort     int                   `json:"proxy_port"`
	Active        *proxyProfileSummary  `json:"active"`
	Draft         *proxyProfileSummary  `json:"draft"`
	Saved         []proxyProfileSummary `json:"saved"`
	Groups        []proxyGroup          `json:"groups,omitempty"`
	Nodes         []proxyNode           `json:"nodes,omitempty"`
	SelectedGroup string                `json:"selected_group,omitempty"`
	Delays        []proxyDelay          `json:"delays,omitempty"`
}

type proxyGroup struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Selected string   `json:"selected,omitempty"`
	Members  []string `json:"members,omitempty"`
}

type proxyNode struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type proxyDelay struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	MS     int    `json:"ms,omitempty"`
}

func (s proxyBrokerResponse) LANMode() bool { return s.Mode == "lan" }

func (s proxyBrokerResponse) RelayMismatch() bool {
	return (s.Mode == "lan" && s.RelayUplink == "lte") || (s.Mode == "lte" && s.RelayUplink == "lan")
}

func (s proxyBrokerResponse) LANHost() string {
	ip, err := netip.ParseAddr(s.LANIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return ""
	}
	return ip.String()
}

func (s proxyBrokerResponse) LANProxyActive() bool {
	return s.LANMode() && s.Enabled && s.Running && s.Ready && s.Attached &&
		s.LANHost() != "" && s.ProxyPort > 0 && s.ProxyPort <= 65535
}

func init() {
	registeredModules = append(registeredModules, Module{
		ID: "lte-proxy", Title: "网络代理", Tabs: proxyTabs,
		Description: "导入 Mihomo 订阅与规则，配置蜂窝透明代理或同一局域网内的显式代理。",
		Get:         proxyModuleGet, Post: proxyModulePost, MaxPostBytes: proxyFormLimit,
	})
}

var proxyStatusCache sampleCache[proxyBrokerResponse]

func (request proxyBrokerRequest) readOnly() bool {
	switch request.Op {
	case "status", "inventory", "delay", "rules":
		return true
	}
	return false
}

func requestProxyBroker(ctx context.Context, request proxyBrokerRequest) (proxyBrokerResponse, error) {
	if !request.readOnly() {
		// Even a timed-out write may already have reached the broker. The next
		// visit must read the device; never reuse a pre-operation status.
		defer proxyStatusCache.invalidate()
	}
	var response proxyBrokerResponse
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", proxySocketPath)
	if err != nil {
		return response, err
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	timeout := 75 * time.Second
	if request.Op == "status" {
		timeout = 4 * time.Second
	}
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return response, err
	}
	encoder := json.NewEncoder(connection)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(request); err != nil {
		return response, err
	}
	line, err := bufio.NewReader(io.LimitReader(connection, proxyBrokerReplyMax+1)).ReadBytes('\n')
	if err != nil {
		return response, err
	}
	if len(line) > proxyBrokerReplyMax {
		return response, errors.New("proxy service response exceeds size limit")
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return proxyBrokerResponse{}, err
	}
	return response, nil
}

func proxyModuleStatus(ctx context.Context) proxyModuleView {
	response := proxyStatusCache.read(4*time.Second, func() proxyBrokerResponse {
		// Share the bounded device read even if its first browser disconnects.
		state, err := requestProxyBroker(context.WithoutCancel(ctx), proxyBrokerRequest{Op: "status"})
		if err != nil {
			return proxyBrokerResponse{}
		}
		return state
	})
	return proxyModuleView{Available: response.OK, State: response}
}

func renderProxyPage(w http.ResponseWriter, status int, view proxyModuleView) {
	view.Tab = proxyTab(view.Tab)
	var page bytes.Buffer
	if err := proxyPage.ExecuteTemplate(&page, "proxy.html", view); err != nil {
		http.Error(w, "暂时无法显示代理配置页。", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

func proxyTab(key string) string {
	for _, tab := range proxyTabs {
		if key == tab.Key {
			return tab.Key
		}
	}
	return proxyTabs[0].Key
}

func proxyCSRF(r *http.Request) string {
	return sessionFormToken(r, "jz02-proxy-csrf-v1")
}

func sessionFormToken(r *http.Request, scope string) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(32) {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(cookie.Value))
	mac.Write([]byte(scope))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func proxyModuleGet(w http.ResponseWriter, r *http.Request) {
	view := proxyModuleStatus(r.Context())
	view.PreviewDraft = r.URL.Query().Get("preview") == "draft" || (view.State.Active == nil && view.State.Draft != nil)
	view.Tab, view.CSRF = r.URL.Query().Get("tab"), proxyCSRF(r)
	if view.Available {
		switch r.URL.Query().Get("result") {
		case "edit-rules":
			if view.State.Draft != nil {
				view.Notice = "分流修改已通过校验，应用草稿后生效。"
			}
		case "stage", "refresh":
			if view.State.Draft != nil {
				view.Notice = "导入并校验完成，草稿已保存。"
			}
		case "apply":
			if view.State.Active != nil {
				view.Notice = "配置已应用。"
			}
		case "activate":
			view.Notice = "已切换到选定的订阅。"
		case "delete":
			view.Notice = "订阅已删除。"
		case "discard":
			view.Notice = "草稿已放弃。"
		case "mode":
			view.Notice = "连接模式已保存。"
		case "enable":
			if view.State.LANProxyActive() {
				view.Notice = "已启用局域网代理。"
			} else if !view.State.LANMode() && view.State.Enabled && view.State.Attached {
				view.Notice = "已启用透明代理。"
			} else if view.State.Enabled {
				view.Notice = "已保存启用设置，等待网络就绪。"
			}
		case "disable":
			if !view.State.Enabled {
				view.Notice = "代理服务已停用。"
			}
		}
	}
	renderProxyPage(w, http.StatusOK, view)
}

func proxyModulePost(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(82 * time.Second))
	// Enhanced forms keep their input on validation errors and fetch the next
	// page once on success. Native forms retain their ordinary PRG flow.
	formJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	jsonReply := formJSON
	showError := func(status int, message string) {
		if jsonReply {
			writeProxyJSON(w, status, map[string]any{"ok": false, "error": message})
			return
		}
		view := proxyModuleStatus(r.Context())
		view.Tab, view.CSRF = r.PostForm.Get("tab"), proxyCSRF(r)
		view.Error = message
		renderProxyPage(w, status, view)
	}
	parseErr := parseProxyForm(r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if parseErr != nil {
		var exceeded *http.MaxBytesError
		if errors.As(parseErr, &exceeded) {
			showError(http.StatusRequestEntityTooLarge, "导入内容超出大小限制。")
			return
		}
		showError(http.StatusBadRequest, "代理配置表单格式无效。")
		return
	}
	op := r.PostForm.Get("op")
	jsonReply = formJSON || op == "rules" || op == "inventory" || op == "delay" || op == "select"
	csrf := proxyCSRF(r)
	if csrf == "" || !hmac.Equal([]byte(csrf), []byte(r.PostForm.Get("csrf"))) {
		showError(http.StatusForbidden, "页面凭据已失效，请刷新后重试。")
		return
	}
	if op != "inventory" && op != "delay" && op != "rules" && r.PostForm.Get("confirm") != "1" {
		showError(http.StatusBadRequest, "请在确认弹窗中确认操作。")
		return
	}
	request := proxyBrokerRequest{Op: op}
	ctx := r.Context()
	if (op == "apply" || op == "activate") && r.PostForm.Has("expected_active") {
		prior := r.PostForm.Get("expected_active")
		if prior != "" && !validProxyDigest(prior) {
			showError(http.StatusBadRequest, "当前生效配置版本无效，请刷新页面。")
			return
		}
		request.ExpectedActive = &prior
	}
	if (op == "stage" || op == "refresh") && r.PostForm.Has("expected_draft") {
		prior := r.PostForm.Get("expected_draft")
		if prior != "" && !validProxyDigest(prior) {
			showError(http.StatusBadRequest, "草稿版本无效，请刷新页面。")
			return
		}
		request.ExpectedDraft = &prior
	}
	if op == "inventory" || op == "delay" || op == "select" {
		request.Digest = r.PostForm.Get("digest")
		if request.Digest != "" && !validProxyDigest(request.Digest) {
			showError(http.StatusBadRequest, "订阅版本无效，请刷新页面。")
			return
		}
	}
	switch op {
	case "stage":
		url, raw, err := proxyImportSource(r)
		if err != nil {
			showError(http.StatusBadRequest, err.Error())
			return
		}
		request.URL, request.YAML = url, raw
		request.Name = strings.TrimSpace(r.PostForm.Get("profile_name"))
		if len(request.Name) > 96 || !utf8.ValidString(request.Name) {
			showError(http.StatusBadRequest, "订阅名称须为不超过 96 字节的 UTF-8 文本。")
			return
		}
		request.Options = &proxyFormOptions{
			Fallback: r.PostForm.Get("fallback"), PreferredNode: strings.TrimSpace(r.PostForm.Get("preferred_node")),
			ExtraRules: r.PostForm.Get("extra_rules"),
		}
	case "apply", "activate", "delete", "discard", "refresh", "rules", "edit-rules":
		request.Digest = r.PostForm.Get("digest")
		if (op != "refresh" || request.Digest != "") &&
			!validProxyDigest(request.Digest) {
			showError(http.StatusBadRequest, "订阅版本无效，请刷新页面。")
			return
		}
		if op == "rules" {
			offset, err := strconv.Atoi(r.PostForm.Get("offset"))
			if err != nil || offset < 0 || offset >= proxyMaxRules || offset%24 != 0 {
				showError(http.StatusBadRequest, "规则页码无效。")
				return
			}
			request.Offset = offset
		}
		if op == "edit-rules" {
			request.Options = &proxyFormOptions{Fallback: r.PostForm.Get("fallback"), ExtraRules: r.PostForm.Get("extra_rules")}
			if len(request.Options.ExtraRules) > 32<<10 {
				showError(http.StatusBadRequest, "附加规则超过 32 KiB。")
				return
			}
		}
	case "mode":
		request.Mode = r.PostForm.Get("mode")
		switch request.Mode {
		case "lte":
		case "lan":
			request.SSID, request.WiFiPassword = r.PostForm.Get("ssid"), r.PostForm.Get("wifi_password")
			if len(request.SSID) > 32 || !utf8.ValidString(request.SSID) {
				showError(http.StatusBadRequest, "Wi-Fi 名称须为不超过 32 字节的 UTF-8 文本。")
				return
			}
			if len(request.WiFiPassword) > 64 || !utf8.ValidString(request.WiFiPassword) {
				showError(http.StatusBadRequest, "Wi-Fi 密码超出允许范围。")
				return
			}
		default:
			showError(http.StatusBadRequest, "请选择有效的连接模式。")
			return
		}
	case "inventory", "select":
		request.Group, request.Node = r.PostForm.Get("group"), r.PostForm.Get("node")
		if !validProxyAPIName(request.Group) || !validProxyAPIName(request.Node) ||
			(op == "select" && (request.Group == "" || request.Node == "")) {
			showError(http.StatusBadRequest, "策略组或节点无效。")
			return
		}
	case "delay":
		raw := r.PostForm.Get("nodes")
		if len(raw) > 8<<10 || json.Unmarshal([]byte(raw), &request.Names) != nil || len(request.Names) == 0 || len(request.Names) > 8 {
			showError(http.StatusBadRequest, "请一次提交 1 至 8 个节点。")
			return
		}
		for _, name := range request.Names {
			if name == "" || !validProxyAPIName(name) {
				showError(http.StatusBadRequest, "节点名称无效。")
				return
			}
		}
	case "enable", "disable":
	default:
		showError(http.StatusBadRequest, "未知代理操作。")
		return
	}
	var finish func(bool)
	if !request.readOnly() {
		id := "proxy-" + op
		if op == "mode" {
			id += "-" + request.Mode
		}
		finish = startIndicator(r, id)
	}
	response, err := requestProxyBroker(ctx, request)
	if finish != nil {
		finish(err == nil && response.OK)
	}
	if err != nil {
		showError(http.StatusServiceUnavailable, "未收到代理服务的确认，请刷新查看实际状态。")
		return
	}
	if !response.OK {
		message := response.Error
		if message == "" || len(message) > 512 {
			message = "代理操作未完成。请查看配置及当前网络状态。"
		}
		showError(http.StatusBadRequest, message)
		return
	}
	if op == "rules" || op == "inventory" || op == "delay" || op == "select" {
		result := map[string]any{"ok": true}
		switch op {
		case "rules":
			result["rule_page"] = response.RulePage
		case "inventory":
			result["running"], result["groups"], result["nodes"] = response.Running, response.Groups, response.Nodes
			result["selected_group"] = response.SelectedGroup
		case "delay":
			result["delays"] = response.Delays
		}
		writeProxyJSON(w, http.StatusOK, result)
		return
	}
	destination := proxyModulePath + "?tab=" + proxyTab(r.PostForm.Get("tab")) + "&result=" + op
	if op == "stage" || op == "refresh" || op == "edit-rules" {
		destination = proxyModulePath + "?tab=subscriptions&result=" + op + "#proxy-draft"
	}
	if formJSON {
		writeProxyJSON(w, http.StatusOK, map[string]any{"ok": true, "location": destination})
		return
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func writeProxyJSON(w http.ResponseWriter, status int, result map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(result)
}

func validProxyDigest(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func validProxyAPIName(value string) bool {
	return len(value) <= 160 && utf8.ValidString(value) && !strings.ContainsAny(value, "\x00\r\n")
}

func parseProxyForm(r *http.Request) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	switch mediaType {
	case "multipart/form-data":
		if err := r.ParseMultipartForm(proxyFormLimit); err != nil {
			return err
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			return err
		}
	default:
		return errors.New("unsupported form type")
	}
	for _, values := range r.PostForm {
		if len(values) != 1 {
			return errors.New("duplicate form field")
		}
	}
	return nil
}

func proxyImportSource(r *http.Request) (string, string, error) {
	url := strings.TrimSpace(r.PostForm.Get("source_url"))
	raw := r.PostForm.Get("source_yaml")
	count := 0
	if url != "" {
		count++
	}
	if strings.TrimSpace(raw) != "" {
		count++
	}
	var hasFile bool
	if r.MultipartForm != nil {
		for name, files := range r.MultipartForm.File {
			if name != "source_file" || len(files) != 1 {
				return "", "", errors.New("请只选择一个 YAML 文件。")
			}
			hasFile = true
			count++
		}
	}
	if count != 1 {
		return "", "", errors.New("请从文件、粘贴内容或订阅地址中选择一种导入方式。")
	}
	if len(r.PostForm.Get("extra_rules")) > 32<<10 {
		return "", "", errors.New("附加规则超出 32 KiB。")
	}
	if len(url) > 4096 {
		return "", "", errors.New("订阅地址超出长度限制。")
	}
	if url != "" {
		return url, "", nil
	}
	if !hasFile {
		if len(raw) > proxyImportLimit {
			return "", "", errors.New("YAML 内容超出 2 MiB。")
		}
		if !utf8.ValidString(raw) {
			return "", "", errors.New("请使用 UTF-8 编码的 YAML。")
		}
		return "", raw, nil
	}
	file, _, err := r.FormFile("source_file")
	if err != nil {
		return "", "", errors.New("无法读取上传的 YAML 文件。")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, proxyImportLimit+1))
	if err != nil || len(data) == 0 {
		return "", "", errors.New("上传的 YAML 文件为空或无法读取。")
	}
	if len(data) > proxyImportLimit {
		return "", "", errors.New("YAML 文件超出 2 MiB。")
	}
	if !utf8.Valid(data) {
		return "", "", errors.New("请使用 UTF-8 编码的 YAML 文件。")
	}
	return "", string(data), nil
}
