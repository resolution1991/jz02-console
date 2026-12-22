package main

import (
	"context"
	"net/http"
	"strconv"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"jz02-console/internal/indicator"
)

type indicatorContextKey struct{}

// Only production POST requests can emit events. A full queue or a missing
// observer drops the notification without waiting or changing the operation.
func withIndicators(next http.Handler) http.Handler {
	var serial atomic.Uint64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			token := strconv.FormatUint(serial.Add(1), 10)
			send := func(id, phase string) {
				if !indicator.Allowed(id, phase) {
					return
				}
				fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
				if err != nil {
					return
				}
				defer unix.Close(fd)
				_ = unix.Sendto(fd, []byte(phase+" "+id+" "+token), unix.MSG_DONTWAIT,
					&unix.SockaddrUnix{Name: indicator.NotifyPath})
			}
			r = r.WithContext(context.WithValue(r.Context(), indicatorContextKey{}, send))
		}
		next.ServeHTTP(w, r)
	})
}

func signalIndicator(r *http.Request, id string) {
	if send, _ := r.Context().Value(indicatorContextKey{}).(func(string, string)); send != nil {
		send(id, "signal")
	}
}

func startIndicator(r *http.Request, id string) func(bool) {
	send, _ := r.Context().Value(indicatorContextKey{}).(func(string, string))
	if send == nil {
		return func(bool) {}
	}
	send(id, "start")
	return func(ok bool) {
		if ok {
			send(id, "success")
		} else {
			send(id, "error")
		}
	}
}
