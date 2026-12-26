package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed ui/*.html ui/*.css ui/*.js ui/*.svg docs/module-development.md
var ui embed.FS

type ModuleCard struct {
	Title       string
	Description string
	Href        string
	Tabs        []ModuleTab
}

// Register a module at /modules/{ID} by providing its authenticated read handler
// and, if it has settings, a same-origin POST handler that validates those settings.
type Module struct {
	ID             string
	Title          string
	Description    string
	Tabs           []ModuleTab
	Get            http.HandlerFunc
	Post           http.HandlerFunc
	MaxPostBytes   int64
	Reauthenticate bool
}

var registeredModules []Module
var moduleID = regexp.MustCompile("^[a-z][a-z0-9-]{0,47}$")

type pageView struct {
	Page          string
	Data          Snapshot
	Modules       []ModuleCard
	Error         string
	Notice        string
	Username      string
	ReconnectURL  string
	ReturnTo      string
	ModuleExample string
	Settings      settingsView
}

type console struct {
	auth              *authState
	templates         *template.Template
	modules           []ModuleCard
	adminPath         string
	setupDigest       [32]byte
	configSocket      string
	listeners         []string
	configStatusCache sampleCache[configResponse]
}

func newConsole(config consoleConfig, hosts map[string]bool, modules []Module) (http.Handler, error) {
	templates, err := template.ParseFS(ui, "ui/login.html", "ui/setup.html", "ui/console.html", "ui/settings.html", "ui/shell.html", "ui/device.html", "ui/modules.html", "ui/error.html")
	if err != nil {
		return nil, err
	}
	assets, err := ui.ReadDir("ui")
	if err != nil {
		return nil, err
	}
	developmentDoc, err := ui.ReadFile("docs/module-development.md")
	if err != nil {
		return nil, err
	}
	app := &console{
		auth:         newAuthState(config.Admin),
		templates:    templates,
		adminPath:    config.AdminPath,
		setupDigest:  config.SetupDigest,
		configSocket: config.ConfigSocket,
		listeners:    config.Listeners,
	}
	mux := http.NewServeMux()
	for _, asset := range assets {
		name := asset.Name()
		contentType := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml"}[path.Ext(name)]
		if contentType == "" {
			continue
		}
		data, err := ui.ReadFile("ui/" + name)
		if err != nil {
			return nil, err
		}
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
		serveAsset := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			if r.URL.Query().Get("v") == "" {
				w.Header().Set("Cache-Control", "public, no-cache")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=3600")
			}
			w.Header().Set("ETag", etag)
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
		}
		mux.HandleFunc("GET /assets/"+name, serveAsset)
		if name == "icon.svg" {
			mux.HandleFunc("GET /favicon.ico", serveAsset)
		}
	}
	mux.HandleFunc("GET /login", app.loginForm)
	mux.HandleFunc("POST /login", app.login)
	mux.HandleFunc("GET /setup", app.setupForm)
	mux.HandleFunc("POST /setup", app.setup)
	mux.HandleFunc("POST /logout", app.logout)
	mux.Handle("GET /{$}", app.requireSession(app.page("overview")))
	mux.Handle("GET /network", app.requireSession(app.page("network")))
	mux.Handle("GET /services", app.requireSession(app.page("services")))
	mux.Handle("GET /services/detail", app.requireSession(serviceDetail))
	mux.Handle("GET /modules", app.requireSession(app.page("modules")))
	mux.Handle("GET /settings", app.requireSession(app.settings))
	mux.Handle("POST /settings", app.requireSession(app.settingsPost))
	_, example, found := strings.Cut(string(developmentDoc), "```go\n")
	example, _, closed := strings.Cut(example, "\n```")
	if !found || !closed {
		return nil, errors.New("module guide is missing its Go example")
	}
	mux.Handle("GET /modules/docs/development", app.requireSession(func(w http.ResponseWriter, r *http.Request) {
		app.render(w, "console.html", http.StatusOK, pageView{Page: "guide", ModuleExample: example})
	}))
	mux.Handle("GET /modules/development.md", app.requireSession(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `inline; filename="module-development.md"`)
		w.Write(developmentDoc)
	}))

	seen := make(map[string]bool, len(modules))
	for _, module := range modules {
		if !moduleID.MatchString(module.ID) || seen[module.ID] || strings.TrimSpace(module.Title) == "" || module.Get == nil || !validModuleTabs(module.Tabs) {
			return nil, fmt.Errorf("invalid module registration %q", module.ID)
		}
		seen[module.ID] = true
		path := "/modules/" + module.ID
		app.modules = append(app.modules, ModuleCard{Title: module.Title, Description: module.Description, Href: path, Tabs: module.Tabs})
		mux.Handle("GET "+path, app.requireSession(module.Get))
		if path == dockerModulePath {
			mux.Handle("POST "+path+"/import", app.requireSession(dockerImportHandler("/run/jz02-docker.sock")))
		}
		if module.Post != nil {
			mux.Handle("POST "+path, app.requireSession(app.modulePost(module)))
		}
	}
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		app.render(w, "error.html", http.StatusNotFound, pageView{Error: "找不到这个管理页面。请从系统概览重新选择要使用的功能。"})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		policy := "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
		switch r.URL.Path {
		case "/", "/login", "/setup", "/network", "/modules", "/modules/docs/development", sakuraModulePath, relayModulePath:
			policy += "; script-src 'self'"
		case proxyModulePath, dockerModulePath, ledModulePath, "/settings", "/services":
			policy += "; script-src 'self'; connect-src 'self'"
		}
		h.Set("Content-Security-Policy", policy)
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		if r.TLS == nil || !hosts[requestHostname(r.Host)] {
			http.Error(w, "无法访问此管理地址。", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func requestHostname(authority string) string {
	if !strings.Contains(authority, ":") {
		return strings.ToLower(authority)
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return ""
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return ""
	}
	return strings.ToLower(host)
}

func sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) > 0 {
		return len(origins) == 1 && origins[0] == "https://"+r.Host
	}
	referer, err := url.Parse(r.Referer())
	return err == nil && referer.Scheme == "https" && referer.Host == r.Host && referer.User == nil
}

func (a *console) modulePost(module Module) http.HandlerFunc {
	limit := module.MaxPostBytes
	if limit <= 0 {
		limit = 16 << 10
	}
	var upload chan struct{}
	if limit > 16<<10 {
		upload = make(chan struct{}, 1)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			a.requestError(w, r, http.StatusForbidden, "请从当前管理页面重新提交。")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if upload != nil {
			select {
			case upload <- struct{}{}:
				defer func() { <-upload }()
			default:
				w.Header().Set("Retry-After", "5")
				a.requestError(w, r, http.StatusTooManyRequests, "代理配置正在处理，请稍后重试。")
				return
			}
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(20 * time.Second))
		}
		if module.Reauthenticate && !a.confirmModulePassword(w, r) {
			return
		}
		module.Post(w, r)
	}
}

func (a *console) confirmModulePassword(w http.ResponseWriter, r *http.Request) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil {
		switch contentType {
		case "multipart/form-data":
			err = r.ParseMultipartForm(64 << 10)
		case "application/x-www-form-urlencoded":
			err = r.ParseForm()
		default:
			err = errors.New("unsupported form content type")
		}
	}
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			a.requestError(w, r, http.StatusRequestEntityTooLarge, "提交内容超出大小限制。")
		} else {
			a.requestError(w, r, http.StatusBadRequest, "请从模块页面提交有效表单。")
		}
		return false
	}
	values := r.PostForm["current_password"]
	if len(values) != 1 || values[0] == "" {
		a.requestError(w, r, http.StatusBadRequest, "请输入当前管理台口令。")
		return false
	}
	select {
	case a.auth.verify <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		a.requestError(w, r, http.StatusTooManyRequests, "已有验证正在处理，请稍后重试。")
		return false
	}
	defer func() { <-a.auth.verify }()
	if !a.auth.activeSession(r, time.Now()) {
		a.redirectSignIn(w, r)
		return false
	}
	if !a.auth.allowAttempt(r.RemoteAddr, time.Now()) {
		signalIndicator(r, "auth-limited")
		w.Header().Set("Retry-After", "60")
		a.requestError(w, r, http.StatusTooManyRequests, "验证尝试过于频繁，请稍后重试。")
		return false
	}
	admin := a.auth.currentAdmin()
	if !admin.matches(admin.Name, values[0]) {
		a.requestError(w, r, http.StatusUnauthorized, "当前管理台口令不正确。")
		return false
	}
	a.auth.releaseAttempt(r.RemoteAddr)
	return true
}

func (a *console) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.auth.activeSession(r, time.Now()) {
			a.redirectSignIn(w, r)
			return
		}
		next(w, r)
	}
}

// Keep only known read-only destinations when returning from sign-in.
func (a *console) signInDestination(raw string) string {
	dest, err := url.ParseRequestURI(raw)
	if err != nil || dest.IsAbs() || dest.Host != "" {
		return "/"
	}
	switch dest.Path {
	case "/network", "/services", "/modules", "/settings", "/modules/docs/development", "/modules/development.md":
		return dest.Path
	}
	for _, module := range a.modules {
		if dest.Path == module.Href {
			if dest.Path == dockerModulePath {
				if target, valid := dockerDestination(dest.Query()); valid {
					return target
				}
				return dest.Path
			}
			for _, tab := range module.Tabs {
				if dest.Query().Get("tab") == tab.Key {
					target := dest.Path + "?tab=" + tab.Key
					if module.Href == relayModulePath {
						if tab.Key == "routes" {
							if draft, ok := dockerRouteDraft(dest.Query()); ok {
								return dockerDraftURL(draft)
							}
						}
						if tab.Key == "routes" || tab.Key == "uplink" {
							if next := relayReturnTo(dest.Query().Get("next")); next != "" {
								return target + "&next=" + next
							}
						}
					}
					if module.Href == proxyModulePath && tab.Key == "routing" && dest.Query().Get("preview") == "draft" {
						target += "&preview=draft"
					}
					return target
				}
			}
			return dest.Path
		}
	}
	return "/"
}

func (a *console) redirectSignIn(w http.ResponseWriter, r *http.Request) {
	target := "/login"
	if a.auth.currentAdmin().Name == "" {
		target = "/setup"
	} else if r.Method == http.MethodGet {
		if dest := a.signInDestination(r.URL.RequestURI()); dest != "/" {
			target += "?next=" + url.QueryEscape(dest)
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (a *console) requestError(w http.ResponseWriter, r *http.Request, status int, message string) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": message})
		return
	}
	a.render(w, "error.html", status, pageView{Error: message, ReturnTo: a.signInDestination(r.URL.RequestURI())})
}

func (a *console) render(w http.ResponseWriter, name string, status int, view pageView) {
	view.Modules = a.modules
	var page bytes.Buffer
	if err := a.templates.ExecuteTemplate(&page, name, view); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "页面暂时无法显示。", http.StatusInternalServerError)
		return
	}
	// Error pages also load the shared theme on routes without application scripts.
	if policy := w.Header().Get("Content-Security-Policy"); name == "error.html" && policy != "" && !strings.Contains(policy, "script-src") {
		w.Header().Set("Content-Security-Policy", policy+"; script-src 'self'")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	page.WriteTo(w)
}

func (a *console) page(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		view := pageView{Page: name, Username: a.auth.currentAdmin().Name, Modules: a.modules}
		if name != "modules" {
			view.Data = collectSnapshot(name)
			if name == "network" {
				view.Data.ManagementEntries = managementEntries(view.Data.Interfaces, a.listeners)
			}
		}
		a.render(w, "console.html", http.StatusOK, view)
	}
}

func (a *console) loginForm(w http.ResponseWriter, r *http.Request) {
	if a.auth.currentAdmin().Name == "" {
		a.redirectSignIn(w, r)
		return
	}
	dest := a.signInDestination(r.URL.Query().Get("next"))
	if a.auth.activeSession(r, time.Now()) {
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	view := pageView{ReturnTo: dest}
	if r.URL.Query().Get("from") == "logout" {
		view.Notice = "已退出当前管理会话。"
	}
	a.render(w, "login.html", http.StatusOK, view)
}

func (a *console) login(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		a.render(w, "login.html", http.StatusForbidden, pageView{Error: "请从本页重新提交登录信息。"})
		return
	}
	if a.auth.activeSession(r, time.Now()) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if a.auth.currentAdmin().Name == "" {
		a.redirectSignIn(w, r)
		return
	}
	if !parseSmallForm(w, r) || len(r.PostForm["username"]) != 1 || len(r.PostForm["password"]) != 1 {
		a.render(w, "login.html", http.StatusBadRequest, pageView{Error: "请填写完整的用户名和密码。"})
		return
	}
	dest := a.signInDestination(r.PostForm.Get("next"))
	view := pageView{Username: r.PostForm.Get("username"), ReturnTo: dest}
	busy := func() {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow.Seconds())))
		view.Error = "登录尝试过于频繁，请稍后重试。"
		a.render(w, "login.html", http.StatusTooManyRequests, view)
	}
	select {
	case a.auth.verify <- struct{}{}:
	default:
		busy()
		return
	}
	defer func() { <-a.auth.verify }()
	if !a.auth.allowAttempt(r.RemoteAddr, time.Now()) {
		signalIndicator(r, "auth-limited")
		busy()
		return
	}
	if !a.auth.currentAdmin().matches(r.PostForm.Get("username"), r.PostForm.Get("password")) {
		view.Error = "用户名或密码不正确。"
		a.render(w, "login.html", http.StatusUnauthorized, view)
		return
	}
	if err := a.auth.beginSession(w, time.Now()); err != nil {
		a.requestError(w, r, http.StatusInternalServerError, "暂时无法建立会话。请重新登录。")
		return
	}
	signalIndicator(r, "login")
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (a *console) logout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		a.requestError(w, r, http.StatusForbidden, "请从当前管理页面退出登录。")
		return
	}
	if a.auth.endSession(w, r) {
		signalIndicator(r, "logout")
	}
	http.Redirect(w, r, "/login?from=logout", http.StatusSeeOther)
}

type addresses []string

func (a *addresses) String() string { return strings.Join(*a, ", ") }

func (a *addresses) Set(value string) error {
	address, err := netip.ParseAddrPort(value)
	if err != nil || !address.Addr().Is4() || address.Port() == 0 ||
		!(address.Addr().IsLoopback() || address.Addr().IsPrivate()) {
		return errors.New("listen address must be an explicit private or loopback IPv4 address and port")
	}
	for _, existing := range *a {
		if existing == address.String() {
			return errors.New("duplicate listen address")
		}
	}
	*a = append(*a, address.String())
	return nil
}

type limitedListener struct {
	net.Listener
	tickets chan struct{}
}

func (l limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.tickets <- struct{}{}:
			return &limitedConn{Conn: conn, tickets: l.tickets}, nil
		default:
			conn.Close()
		}
	}
}

type limitedConn struct {
	net.Conn
	tickets chan struct{}
	once    sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { <-c.tickets })
	return err
}

func serve(ctx context.Context, addresses addresses, cert tls.Certificate, handler http.Handler) error {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 4 * time.Second,
		ReadTimeout:       8 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       15 * time.Second,
		MaxHeaderBytes:    8192,
		Protocols:         &protocols,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"http/1.1"},
		},
	}
	var listeners []net.Listener
	config := net.ListenConfig{Control: listenControl}
	for _, address := range addresses {
		listener, err := config.Listen(ctx, "tcp4", address)
		if err != nil {
			for _, opened := range listeners {
				opened.Close()
			}
			return fmt.Errorf("listen %s: %w", address, err)
		}
		listeners = append(listeners, listener)
	}
	defer server.Close()
	tickets := make(chan struct{}, 24)
	results := make(chan error, len(listeners))
	for _, listener := range listeners {
		go func(listener net.Listener) {
			results <- server.Serve(tls.NewListener(limitedListener{listener, tickets}, server.TLSConfig))
		}(listener)
	}
	log.Printf("JZ02 管理台监听 %s", addresses.String())
	select {
	case err := <-results:
		return err
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return server.Shutdown(timeout)
	}
}

func run(args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("jz02-console", flag.ContinueOnError)
	var listen addresses
	flags.Var(&listen, "listen", "private or loopback IPv4 address and port (repeatable)")
	certPath := flags.String("tls-cert", "", "TLS certificate path")
	keyPath := flags.String("tls-key", "", "TLS key path")
	passwordPath := flags.String("password-file", "", "legacy password verifier path")
	statePath := flags.String("admin-state", "", "persistent administrator account path")
	setupTokenPath := flags.String("setup-token-file", "", "first-use bootstrap token path")
	listenPath := flags.String("listen-file", "", "line-separated additional listeners")
	configSocket := flags.String("config-socket", "", "system configuration Unix socket")
	hashPassword := flags.Bool("hash-password", false, "read one password from stdin and print its verifier")
	issuePassword := flags.Bool("issue-password", false, "generate and print a random password and verifier as JSON")
	prepareProxy := flags.Bool("prepare-proxy-import", false, "compile one bounded local proxy import request from stdin")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("unexpected positional arguments")
	}
	if *prepareProxy {
		if flags.NFlag() != 1 {
			return errors.New("proxy import worker accepts no additional flags")
		}
		return runProxyPrepare(input, output)
	}
	if *hashPassword && *issuePassword {
		return errors.New("choose one of -hash-password and -issue-password")
	}
	if *issuePassword {
		credential, err := issueGeneratedPassword()
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(credential)
	}
	if *hashPassword {
		verifier, err := generateVerifier(input)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, verifier)
		return err
	}
	if *listenPath != "" {
		if err := loadListenFile(&listen, *listenPath); err != nil {
			return err
		}
	}
	if len(listen) == 0 || *certPath == "" || *keyPath == "" {
		return errors.New("specify listeners, -tls-cert and -tls-key")
	}
	cert, err := tls.LoadX509KeyPair(*certPath, *keyPath)
	if err != nil {
		return fmt.Errorf("load TLS key pair: %w", err)
	}
	config, err := loadConsoleConfig(*statePath, *passwordPath, *setupTokenPath, *configSocket)
	if err != nil {
		return err
	}
	hosts := make(map[string]bool, len(listen)+1)
	for _, address := range listen {
		ip := netip.MustParseAddrPort(address).Addr()
		hosts[ip.String()] = true
		if ip.IsLoopback() {
			hosts["localhost"] = true
		}
	}
	config.Listeners = listen
	handler, err := newConsole(config, hosts, registeredModules)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, listen, cert, withIndicators(handler))
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Fatal(err)
	}
}
