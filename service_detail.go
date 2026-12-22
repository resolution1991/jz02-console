package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

type unitDetail struct {
	Load, Active, Sub, Result, PID, Restarts, Changed string
}

func readUnitDetail(ctx context.Context, name string) (unitDetail, error) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/systemctl", "show", "--no-pager",
		"--property=LoadState,ActiveState,SubState,Result,MainPID,NRestarts,StateChangeTimestamp", "--", name)
	cmd.Env = []string{"LC_ALL=C", "SYSTEMD_COLORS=0", "SYSTEMD_PAGER=cat"}
	output, err := cmd.Output()
	if err != nil {
		return unitDetail{}, err
	}
	var d unitDetail
	for _, line := range strings.Split(string(output), "\n") {
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch key {
		case "LoadState":
			d.Load = value
		case "ActiveState":
			d.Active = value
		case "SubState":
			d.Sub = value
		case "Result":
			d.Result = value
		case "MainPID":
			d.PID = value
		case "NRestarts":
			d.Restarts = value
		case "StateChangeTimestamp":
			d.Changed = value
		}
	}
	if d.Load == "" || d.Load == "not-found" || d.Active == "" {
		return unitDetail{}, errors.New("unit details unavailable")
	}
	return d, nil
}

// One systemctl show process at a time, only while a user requests details.
var unitReader = make(chan struct{}, 1)

func serviceDetail(w http.ResponseWriter, r *http.Request) {
	serveUnitDetail(w, r, func() Snapshot { return collectSnapshot("services") }, readUnitDetail)
}

func serveUnitDetail(w http.ResponseWriter, r *http.Request, sample func() Snapshot, read func(context.Context, string) (unitDetail, error)) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	reject := func(code int, message string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	query := r.URL.Query()
	name := query.Get("unit")
	if len(query) != 1 || len(query["unit"]) != 1 || name == "" || len(name) > 255 || !strings.HasSuffix(name, ".service") {
		reject(http.StatusBadRequest, "请选择页面列出的服务。")
		return
	}
	view := sample()
	if view.FailedCount < 0 {
		reject(http.StatusServiceUnavailable, "服务列表暂不可读，请稍后重试。")
		return
	}
	present := false
	for _, row := range view.Services {
		if row.Name == name {
			present = true
			break
		}
	}
	if !present {
		reject(http.StatusNotFound, "此单元已不在采样列表中，请刷新服务列表。")
		return
	}
	select {
	case unitReader <- struct{}{}:
		defer func() { <-unitReader }()
	default:
		w.Header().Set("Retry-After", "2")
		reject(http.StatusTooManyRequests, "另一个单元正在读取，请稍后重试。")
		return
	}
	d, err := read(r.Context(), name)
	if err != nil {
		reject(http.StatusServiceUnavailable, "暂时无法读取此单元的详情。")
		return
	}
	json.NewEncoder(w).Encode(d)
}
