package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type settingsView struct {
	WiFiSSID      string
	WiFiGateway   string
	SSHUsername   string
	AdminUsername string
	Available     bool
	AdminWritable bool
	Draft         settingsDraft
}

// Only keep non-secret fields for a failed edit, separately from the device's
// current values shown in each collapsed summary.
type settingsDraft struct {
	AdminAction string
	Section     string
	Username    string
	SSID        string
	Gateway     string
}

type configRequest struct {
	Op       string  `json:"op"`
	SSID     string  `json:"ssid,omitempty"`
	Gateway  string  `json:"gateway,omitempty"`
	Username string  `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}

type configResponse struct {
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	ReconnectURL string `json:"reconnect_url"`
	WiFi         struct {
		SSID    string `json:"ssid"`
		Gateway string `json:"gateway"`
	} `json:"wifi"`
	SSH struct {
		Username string `json:"username"`
	} `json:"ssh"`
}

func (a *console) manage(ctx context.Context, request configRequest) (configResponse, error) {
	if request.Op != "status" {
		defer a.configStatusCache.invalidate()
	}
	var response configResponse
	if a.configSocket == "" {
		return response, errors.New("management socket is unconfigured")
	}
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", a.configSocket)
	if err != nil {
		return response, err
	}
	defer connection.Close()
	ctxDone := context.AfterFunc(ctx, func() { connection.Close() })
	defer ctxDone()
	timeout := 25 * time.Second
	if request.Op == "status" {
		timeout = 2 * time.Second
	}
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return response, err
	}
	if err := json.NewEncoder(connection).Encode(request); err != nil {
		return response, err
	}
	line, err := bufio.NewReaderSize(connection, 8192).ReadSlice('\n')
	if err != nil {
		return response, err
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return configResponse{}, err
	}
	return response, nil
}

func parseSmallForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		return false
	}
	for _, values := range r.PostForm {
		if len(values) != 1 {
			return false
		}
	}
	return true
}

func (a *console) setupForm(w http.ResponseWriter, r *http.Request) {
	if a.auth.currentAdmin().Name != "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	a.render(w, "setup.html", http.StatusOK, pageView{})
}

func (a *console) setup(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		a.render(w, "setup.html", http.StatusForbidden, pageView{Error: "请从本页重新提交设置。"})
		return
	}
	if !parseSmallForm(w, r) {
		a.render(w, "setup.html", http.StatusBadRequest, pageView{Error: "表单格式无效。"})
		return
	}
	select {
	case a.auth.verify <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		a.render(w, "setup.html", http.StatusTooManyRequests, pageView{Error: "已有验证正在处理，请稍后重试。"})
		return
	}
	defer func() { <-a.auth.verify }()
	if a.auth.currentAdmin().Name != "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if !a.auth.allowAttempt(r.RemoteAddr, time.Now()) {
		signalIndicator(r, "auth-limited")
		w.Header().Set("Retry-After", "60")
		a.render(w, "setup.html", http.StatusTooManyRequests, pageView{Error: "尝试过于频繁，请稍后重试。"})
		return
	}
	user := r.PostForm.Get("username")
	pass := r.PostForm.Get("password")
	digest := sha256.Sum256([]byte(r.PostForm.Get("setup_token")))
	if subtle.ConstantTimeCompare(digest[:], a.setupDigest[:]) != 1 {
		a.render(w, "setup.html", http.StatusUnauthorized, pageView{Username: user, Error: "初始化令牌不正确，请核对部署时提供的令牌。"})
		return
	}
	if !adminUsername.MatchString(user) {
		a.render(w, "setup.html", http.StatusBadRequest, pageView{Username: user, Error: "管理员名称为 3–32 位，以英文字母开头，允许字母、数字、点、下划线和连字符。"})
		return
	}
	if !validPassword(pass) || pass != r.PostForm.Get("confirm_password") {
		a.render(w, "setup.html", http.StatusBadRequest, pageView{Username: user, Error: "请输入两次相同的单行口令，至少 8 个字符，最多 128 个 UTF-8 字节。"})
		return
	}
	finish := startIndicator(r, "setup")
	saved := false
	defer func() { finish(saved) }()
	encoded, err := encodePasswordVerifier(pass, consoleRounds)
	if err != nil {
		a.render(w, "setup.html", http.StatusInternalServerError, pageView{Error: "暂时无法生成管理员凭据。"})
		return
	}
	admin, err := parseAdmin(user, encoded)
	if err != nil {
		a.render(w, "setup.html", http.StatusInternalServerError, pageView{Error: "暂时无法创建管理员。"})
		return
	}
	if err := saveAdmin(a.adminPath, admin, true); err != nil {
		a.render(w, "setup.html", http.StatusInternalServerError, pageView{Error: "暂时无法保存管理员。若已设置，请返回登录。"})
		return
	}
	saved = true
	clear(a.setupDigest[:])
	a.auth.replaceAdmin(admin)
	if err := a.auth.beginSession(w, time.Now()); err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *console) settingsView(ctx context.Context) pageView {
	admin := a.auth.currentAdmin().Name
	view := pageView{Page: "settings", Username: admin, Settings: settingsView{AdminUsername: admin, AdminWritable: a.adminPath != ""}}
	result := a.configStatusCache.read(4*time.Second, func() configResponse {
		state, err := a.manage(context.WithoutCancel(ctx), configRequest{Op: "status"})
		if err != nil {
			return configResponse{}
		}
		return state
	})
	if result.OK {
		view.Settings.Available = true
		view.Settings.WiFiSSID = result.WiFi.SSID
		view.Settings.WiFiGateway = result.WiFi.Gateway
		view.Settings.SSHUsername = result.SSH.Username
	}
	return view
}

const resultCookie = "__Host-jz02-settings-result"
const resultTTL = 2 * time.Minute

func signSettingsResult(session, payload string) string {
	mac := hmac.New(sha256.New, []byte(session))
	mac.Write([]byte("jz02-settings-result-v1|" + payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func redirectSettingsResult(w http.ResponseWriter, r *http.Request, session, op, reconnect string) {
	expires := time.Now().Add(resultTTL)
	payload := strings.Join([]string{op, reconnect, strconv.FormatInt(expires.Unix(), 10)}, "|")
	cookie := authCookie(payload+"|"+signSettingsResult(session, payload), expires, int(resultTTL.Seconds()))
	cookie.Name = resultCookie
	http.SetCookie(w, cookie)
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (a *console) settings(w http.ResponseWriter, r *http.Request) {
	view := a.settingsView(r.Context())
	if receipt, err := r.Cookie(resultCookie); err == nil {
		clearCookie := authCookie("", time.Unix(1, 0), -1)
		clearCookie.Name = resultCookie
		http.SetCookie(w, clearCookie)
		parts := strings.SplitN(receipt.Value, "|", 4)
		session, err := r.Cookie(sessionCookie)
		if len(parts) == 4 && err == nil {
			payload := strings.Join(parts[:3], "|")
			expiry, parseErr := strconv.ParseInt(parts[2], 10, 64)
			now := time.Now()
			if parseErr == nil && expiry > now.Unix() && expiry <= now.Add(resultTTL).Unix() &&
				hmac.Equal([]byte(parts[3]), []byte(signSettingsResult(session.Value, payload))) {
				switch parts[0] {
				case "wifi":
					view.Notice = "热点配置已保存。请连接更新后的热点。"
					if safeReconnect(parts[1]) {
						view.ReconnectURL = parts[1]
					}
				case "ssh":
					view.Notice = "SSH 登录配置已保存。下次 SSH 登录时请使用更新后的账户和密码。"
				case "admin":
					view.Notice = "Web 管理账户已保存。其他设备需要使用更新后的凭据重新登录。"
				}
			}
		}
	}
	a.render(w, "console.html", http.StatusOK, view)
}

func (a *console) settingsPost(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		a.requestError(w, r, http.StatusForbidden, "请从当前管理页面重新提交。")
		return
	}
	wifiJSON := func() bool { return r.PostForm.Get("op") == "wifi" && r.Header.Get("Accept") == "application/json" }
	displayError := func(status int, message string) {
		if wifiJSON() {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
			return
		}
		view := a.settingsView(r.Context())
		view.Error = message
		switch op := r.PostForm.Get("op"); op {
		case "admin", "ssh", "wifi":
			view.Settings.Draft = settingsDraft{
				Section: op, Username: r.PostForm.Get("username"),
				SSID: r.PostForm.Get("ssid"), Gateway: r.PostForm.Get("gateway"),
			}
			if action := r.PostForm.Get("edit_mode"); op == "admin" && (action == "both" || action == "password") {
				view.Settings.Draft.AdminAction = action
			}
		}
		a.render(w, "console.html", status, view)
	}
	if !parseSmallForm(w, r) {
		displayError(http.StatusBadRequest, "表单格式无效。")
		return
	}
	op := r.PostForm.Get("op")
	if op != "admin" && op != "wifi" && op != "ssh" {
		displayError(http.StatusBadRequest, "未知配置项。")
		return
	}
	select {
	case a.auth.verify <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		displayError(http.StatusTooManyRequests, "已有验证或保存操作正在处理，请稍后重试。")
		return
	}
	defer func() { <-a.auth.verify }()
	if !a.auth.activeSession(r, time.Now()) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if !a.auth.allowAttempt(r.RemoteAddr, time.Now()) {
		signalIndicator(r, "auth-limited")
		w.Header().Set("Retry-After", "60")
		displayError(http.StatusTooManyRequests, "验证尝试过于频繁，请稍后重试。")
		return
	}
	admin := a.auth.currentAdmin()
	if !admin.matches(admin.Name, r.PostForm.Get("current_password")) {
		displayError(http.StatusUnauthorized, "当前管理台口令不正确。")
		return
	}
	a.auth.releaseAttempt(r.RemoteAddr)
	user := r.PostForm.Get("username")
	pass := r.PostForm.Get("password")
	confirm := r.PostForm.Get("confirm_password")
	if (op == "admin" || op == "ssh") && pass != confirm {
		displayError(http.StatusBadRequest, "两次输入的口令不一致。")
		return
	}
	if op == "admin" {
		status, message := a.updateAdmin(r, admin, user, pass)
		if status != http.StatusOK {
			displayError(status, message)
			return
		}
		session, err := a.auth.issueSession(w, time.Now())
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		redirectSettingsResult(w, r, session, op, "")
		return
	}
	request := configRequest{Op: op, Password: &pass}
	if op == "wifi" {
		request.SSID, request.Gateway = r.PostForm.Get("ssid"), r.PostForm.Get("gateway")
	} else {
		request.Username = user
	}
	finish := startIndicator(r, "settings-"+op)
	result, err := a.manage(r.Context(), request)
	finish(err == nil && result.OK)
	if err != nil {
		displayError(http.StatusServiceUnavailable, "暂未确认保存结果。请通过 USB 管理入口重新检查系统配置。")
		return
	}
	if !result.OK {
		message := result.Error
		if message == "" || len(message) > 512 {
			message = "系统配置保存失败。"
		}
		displayError(http.StatusBadRequest, message)
		return
	}
	reconnect := ""
	if op == "wifi" && safeReconnect(result.ReconnectURL) {
		reconnect = result.ReconnectURL
	}
	if wifiJSON() {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "reconnect": reconnect})
		return
	}
	session, _ := r.Cookie(sessionCookie) // activeSession was checked under the verification lock above.
	redirectSettingsResult(w, r, session.Value, op, reconnect)
}

func (a *console) updateAdmin(r *http.Request, admin adminCredential, user, pass string) (status int, message string) {
	if a.adminPath == "" {
		return http.StatusServiceUnavailable, "当前管理台未启用管理员设置保存。"
	}
	if !adminUsername.MatchString(user) {
		return http.StatusBadRequest, "管理员名称为 3–32 位，以英文字母开头，允许字母、数字、点、下划线和连字符。"
	}
	if pass != "" && !validPassword(pass) {
		return http.StatusBadRequest, "新口令须为单行文本，至少 8 个字符，最多 128 个 UTF-8 字节。"
	}
	if pass == "" && user == admin.Name {
		return http.StatusBadRequest, "请输入新的用户名或口令。"
	}
	finish := startIndicator(r, "settings-admin")
	defer func() { finish(status == http.StatusOK) }()
	encoded := admin.EncodedVerifier
	if pass != "" {
		var err error
		encoded, err = encodePasswordVerifier(pass, consoleRounds)
		if err != nil {
			return http.StatusInternalServerError, "暂时无法生成管理员凭据。"
		}
	}
	next, err := parseAdmin(user, encoded)
	if err != nil {
		return http.StatusInternalServerError, "暂时无法更新管理员凭据。"
	}
	if err := saveAdmin(a.adminPath, next, false); err != nil {
		return http.StatusInternalServerError, "暂时无法保存管理员凭据。"
	}
	a.auth.replaceAdmin(next)
	return http.StatusOK, "管理员设置已保存。"
}

func safeReconnect(raw string) bool {
	dest, err := url.Parse(raw)
	if err != nil || dest.Scheme != "https" || dest.User != nil || dest.Port() != "8443" ||
		dest.RawQuery != "" || dest.Fragment != "" || dest.Path != "/" {
		return false
	}
	ip, err := netip.ParseAddr(dest.Hostname())
	return err == nil && ip.Is4() && ip.IsPrivate()
}
