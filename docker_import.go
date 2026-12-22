package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"time"
)

const (
	dockerMinImportSize int64 = 1024
	dockerMaxImportSize int64 = 512 << 20
)

// The authenticated router supplies the session check. The archive is streamed directly
// to the privileged local broker, so the console needs neither a spool file nor Docker access.
func dockerImportHandler(socket string) http.HandlerFunc {
	active := make(chan struct{}, 1)
	return func(w http.ResponseWriter, r *http.Request) {
		respond := func(status int, message string) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(struct {
				OK    bool   `json:"ok"`
				Error string `json:"error,omitempty"`
			}{status == http.StatusOK, message})
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			respond(http.StatusMethodNotAllowed, "请通过镜像页面上传文件。")
			return
		}
		token := sessionFormToken(r, dockerCSRF)
		submitted := r.Header.Values("X-JZ02-CSRF")
		if !sameOrigin(r) || token == "" || len(submitted) != 1 || !hmac.Equal([]byte(submitted[0]), []byte(token)) {
			respond(http.StatusForbidden, "请刷新当前镜像页面后重试。")
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/x-tar" || r.Header.Get("Content-Encoding") != "" {
			respond(http.StatusUnsupportedMediaType, "请选择 Docker 导出的未压缩 tar 文件。")
			return
		}
		switch {
		case r.ContentLength < 0:
			respond(http.StatusLengthRequired, "请选择具有确定大小的镜像文件。")
			return
		case r.ContentLength < dockerMinImportSize:
			respond(http.StatusBadRequest, "镜像归档至少需要 1 KiB。")
			return
		case r.ContentLength > dockerMaxImportSize:
			respond(http.StatusRequestEntityTooLarge, "镜像归档超过 512 MiB。")
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			respond(http.StatusConflict, "已有镜像正在导入，请稍后再试。")
			return
		}

		finish := startIndicator(r, "docker-import")
		imported := false
		defer func() { finish(imported) }()
		deadline := time.Now().Add(130 * time.Second)
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline.Add(5 * time.Second))

		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(r.Context(), "unix", socket)
		if err != nil {
			respond(http.StatusServiceUnavailable, "无法连接 Docker 管理服务。")
			return
		}
		defer conn.Close()
		stop := context.AfterFunc(r.Context(), func() { conn.Close() })
		defer stop()
		if err := conn.SetDeadline(deadline); err != nil {
			respond(http.StatusServiceUnavailable, "无法开始传输镜像文件。")
			return
		}
		header := struct {
			Action string `json:"action"`
			Size   int64  `json:"size"`
		}{"load", r.ContentLength}
		if err := json.NewEncoder(conn).Encode(header); err != nil {
			respond(http.StatusServiceUnavailable, "无法将导入请求发送至设备。")
			return
		}
		_, copyErr := io.CopyN(conn, r.Body, r.ContentLength)
		// The broker may reject an archive before consuming the entire body. Close
		// only our outgoing stream so its bounded rejection message can still be read.
		if unix, ok := conn.(*net.UnixConn); ok {
			_ = unix.CloseWrite()
		}
		if copyErr != nil {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		}
		const maxReply = 4096
		line, err := bufio.NewReader(io.LimitReader(conn, maxReply+1)).ReadBytes('\n')
		var result dockerState
		if err == nil && len(line) <= maxReply && json.Unmarshal(line, &result) == nil {
			if !result.OK {
				respond(http.StatusConflict, dockerSafeError(result))
				return
			}
			if copyErr == nil {
				imported = true
				respond(http.StatusOK, "")
				return
			}
		}
		respond(http.StatusServiceUnavailable, "未能确认镜像导入结果，请刷新镜像列表检查。")
	}
}
