package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerImportAuthorizationAndBinaryStream(t *testing.T) {
	const origin = "https://127.0.0.1:8443"
	path := dockerModulePath + "/import"
	dir, err := os.MkdirTemp("", "imp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	app := &console{auth: newAuthState(adminCredential{Name: "fixture"})}
	h := app.requireSession(dockerImportHandler(socket))
	rec := httptest.NewRecorder()
	if _, err := app.auth.issueSession(rec, time.Now()); err != nil {
		t.Fatal(err)
	}
	cookie := rec.Result().Cookies()[0]
	tokenReq := httptest.NewRequest("GET", origin+dockerModulePath, nil)
	tokenReq.AddCookie(cookie)
	token := sessionFormToken(tokenReq, dockerCSRF)
	archive := bytes.Repeat([]byte("\x00\xff\n\x01"), 512)
	var events hookTrace
	post := func(from, media, csrf string, session *http.Cookie, size int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", origin+path, bytes.NewReader(archive))
		r.Header.Set("Origin", from)
		r.Header.Set("Content-Type", media)
		r.Header.Set("X-JZ02-CSRF", csrf)
		r.ContentLength = size
		if session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, events.observe(r))
		return w
	}
	for _, v := range []struct {
		from, media, csrf string
		cookie            *http.Cookie
		size              int64
		status            int
	}{
		{origin, "application/x-tar", token, nil, 2048, 303},
		{"https://other.invalid", "application/x-tar", token, cookie, 2048, 403},
		{origin, "application/x-tar", "wrong", cookie, 2048, 403},
		{origin, "text/plain", token, cookie, 2048, 415},
		{origin, "application/x-tar", token, cookie, -1, 411},
		{origin, "application/x-tar", token, cookie, 512, 400},
		{origin, "application/x-tar", token, cookie, dockerMaxImportSize + 1, 413},
	} {
		if got := post(v.from, v.media, v.csrf, v.cookie, v.size).Code; got != v.status {
			t.Fatalf("got %d, want %d", got, v.status)
		}
	}
	events.expect(t)
	gotData := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		b := bufio.NewReader(conn)
		line, err := b.ReadBytes('\n')
		var hdr struct {
			Action string
			Size   int64
		}
		if err != nil || json.Unmarshal(line, &hdr) != nil || hdr.Action != "load" || hdr.Size != int64(len(archive)) {
			gotData <- nil
			return
		}
		data, err := io.ReadAll(b)
		if err != nil {
			gotData <- nil
			return
		}
		gotData <- data
		io.WriteString(conn, "{\"ok\":true}\n")
	}()
	w := post(origin, "application/x-tar", token, cookie, int64(len(archive)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("import failed: %d %s", w.Code, w.Body.String())
	}
	events.expect(t, "docker-import/start", "docker-import/success")
	if !bytes.Equal(<-gotData, archive) {
		t.Fatal("archive modified during streaming")
	}

	// A broker rejecting the announced size before reading the data can still
	// communicate its cause to the operator.
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadBytes('\n')
		io.WriteString(conn, "{\"ok\":false,\"error\":\"设备空间不足。\"}\n")
	}()
	w = post(origin, "application/x-tar", token, cookie, 8<<20)
	events.expect(t, "docker-import/start", "docker-import/error")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "设备空间不足") {
		t.Fatalf("missing early broker rejection: %d %s", w.Code, w.Body.String())
	}
}
