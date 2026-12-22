package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServiceDetailRequiresSampledUnit(t *testing.T) {
	good := Snapshot{Services: []ServiceRow{{Name: "ssh.service"}}, FailedCount: 0}
	for _, tc := range []struct {
		query    string
		snapshot Snapshot
		status   int
		reads    int
	}{
		{"unit=ssh.service", good, http.StatusOK, 1},
		{"unit=missing.service", good, http.StatusNotFound, 0},
		{"unit=ssh.service&unit=ssh.service", good, http.StatusBadRequest, 0},
		{"unit=ssh.service&foo=x", good, http.StatusBadRequest, 0},
		{"unit=-p", good, http.StatusBadRequest, 0},
		{"unit=ssh.service", Snapshot{FailedCount: -1}, http.StatusServiceUnavailable, 0},
	} {
		count := 0
		w := httptest.NewRecorder()
		serveUnitDetail(w, httptest.NewRequest("GET", "/services/detail?"+tc.query, nil),
			func() Snapshot { return tc.snapshot }, func(_ context.Context, name string) (unitDetail, error) {
				count++
				if name != "ssh.service" {
					t.Fatalf("read unexpected unit %q", name)
				}
				return unitDetail{Active: "active", PID: "234"}, nil
			})
		if w.Code != tc.status || count != tc.reads || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%q: status %d reads %d", tc.query, w.Code, count)
		}
		if count > 0 && !strings.Contains(w.Body.String(), `"PID":"234"`) {
			t.Error("unit details missing from response")
		}
	}
}

func TestServiceDetailBoundedAndHandlesUnavailable(t *testing.T) {
	read := func(_ context.Context, _ string) (unitDetail, error) {
		return unitDetail{}, errors.New("private systemctl output")
	}
	sample := func() Snapshot { return Snapshot{Services: []ServiceRow{{Name: "clock.service"}}} }
	attempt := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		serveUnitDetail(w, httptest.NewRequest("GET", "/services/detail?unit=clock.service", nil), sample, read)
		return w
	}
	unitReader <- struct{}{}
	busy := attempt()
	<-unitReader
	if busy.Code != http.StatusTooManyRequests || busy.Header().Get("Retry-After") == "" {
		t.Fatalf("unexpected busy status %d", busy.Code)
	}
	unavailable := attempt()
	if unavailable.Code != http.StatusServiceUnavailable || strings.Contains(unavailable.Body.String(), "private systemctl output") {
		t.Fatal("unavailable unit read did not report a bounded error")
	}
}
