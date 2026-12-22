// jz02-indicators translates local facts and fixed console events into scenes.
// The C controller owns the hardware, deadlines and manual/preview overrides.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"jz02-console/internal/indicator"
)

func command(line string) error {
	c, err := net.DialTimeout("unixpacket", "/run/jz02-led.sock", time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	if _, err = c.Write([]byte(line)); err != nil {
		return err
	}
	var packet [4096]byte
	n, err := c.Read(packet[:])
	if err != nil {
		return err
	}
	var result struct {
		OK    bool
		Error string
	}
	if json.Unmarshal(packet[:n], &result) != nil || !result.OK {
		return fmt.Errorf("controller rejected request: %s", result.Error)
	}
	return nil
}

type display struct {
	send                  func(string) error
	base, job, msg        string
	renew, jobEnd, msgEnd time.Time
	msgPriority           int
}

func (d *display) set(p indicator.Preset, ms int, changed bool) bool {
	if p.Source == "" || ms < 100 {
		return false
	}
	line := fmt.Sprintf("set %s %d %d %s %d 100 %s", p.Source, p.Priority, ms, p.Effect, p.Period, p.RGB)
	if err := d.send(line); err != nil {
		log.Printf("set %s: %v", p.Source, err)
		return false
	}
	if changed {
		log.Printf("display request %s", p.Source)
	}
	return true
}

func (d *display) clear(source string) bool {
	if source == "" {
		return true
	}
	if err := d.send("clear " + source); err != nil {
		log.Printf("clear %s: %v", source, err)
		return false
	}
	return true
}

func (d *display) mode(id string, now time.Time) {
	if d.base == id && now.Before(d.renew) {
		return
	}
	p, ok := indicator.Find(id)
	if ok && d.set(p, 120000, id != d.base) {
		d.base = id
		d.renew = now.Add(time.Minute)
	}
}

func (d *display) flash(id string, now time.Time) {
	p, ok := indicator.Find(id)
	if !ok || p.Duration == 0 {
		return
	}
	// A short success must not erase an error. Coalesce repeated lockouts.
	if now.Before(d.msgEnd) && (p.Priority < d.msgPriority || d.msg == id && id == "msg-auth-limited") {
		return
	}
	if d.set(p, p.Duration, true) {
		d.msg, d.msgPriority, d.msgEnd = id, p.Priority, now.Add(time.Duration(p.Duration)*time.Millisecond)
	}
}

func (d *display) activity(q tasks, now time.Time) {
	p, end := q.top(now)
	if p.Source == d.job && end.Equal(d.jobEnd) {
		return
	}
	if p.Source == "" {
		if d.clear(d.job) {
			d.job = ""
			d.jobEnd = time.Time{}
		}
	} else if d.set(p, max(100, int(end.Sub(now).Milliseconds())), true) {
		d.job, d.jobEnd = p.Source, end
	}
}

func receive(ctx context.Context, conn *net.UnixConn, ch chan<- event) {
	defer close(ch)
	var buf [80]byte
	for {
		n, err := conn.Read(buf[:])
		if err != nil {
			return
		}
		if e, ok := parseEvent(string(buf[:n])); ok && n < len(buf) {
			select {
			case ch <- e:
			case <-ctx.Done():
				return
			}
		}
	}
}

func publish(modes []string) error {
	tmp := indicator.ModesPath + ".new"
	if err := os.WriteFile(tmp, []byte(strings.Join(modes, " ")+"\n"), 0640); err != nil {
		return err
	}
	return os.Rename(tmp, indicator.ModesPath)
}

func run(ctx context.Context) error {
	if err := os.Remove(indicator.NotifyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: indicator.NotifyPath, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = os.Chmod(indicator.NotifyPath, 0660); err != nil {
		return err
	}

	events := make(chan event, 16)
	refresh := make(chan struct{}, 1)
	samples := make(chan sample)
	go receive(ctx, conn, events)
	go observe(ctx, refresh, samples)

	d := display{send: command}
	defer func() { d.clear(d.msg); d.clear(d.job); d.clear(d.base); d.clear("job-boot") }()
	boot, _ := indicator.Find("job-boot")
	d.set(boot, boot.Duration, true)
	var p policy
	var q tasks
	var previous []string
	var deadline <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-events:
			if !ok {
				return errors.New("notification socket closed")
			}
			now := time.Now()
			if e.phase == "signal" {
				d.flash("msg-"+e.id, now)
				continue
			}
			q.update(e, now)
			if e.phase != "start" {
				d.flash("msg-"+e.phase+"-"+e.id, now)
				select {
				case refresh <- struct{}{}:
				default:
				}
			}
		case s := <-samples:
			now := time.Now()
			modes, msg := p.evaluate(s, now)
			if s.ControllerChanged || s.Units != nil && s.Units["jz02-led"] != "active" {
				// The controller lost its in-memory layers. Reapply on restart.
				d.renew, d.jobEnd = time.Time{}, time.Time{}
			}
			d.mode(modes[0], now)
			if !slices.Equal(previous, modes) {
				if err := publish(modes); err != nil {
					log.Printf("publish: %v", err)
				} else {
					previous = modes
				}
			}
			if msg != "" {
				d.flash(msg, now)
			}
		case <-deadline:
			q.update(event{}, time.Now())
		}
		d.activity(q, time.Now())
		deadline = nil
		if len(q) > 0 {
			_, end := q.top(time.Now())
			if !end.IsZero() {
				deadline = time.After(time.Until(end))
			}
		}
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
