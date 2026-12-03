package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §10: flotillad's scheduled read. Nothing else runs reads on a clock, so without it a host's diagnose layer goes unknown a day
// after the last probe. flotillad runs it for itself (actor flotillad): it is not an operator's probe and no API, MCP tool or agent reaches it.

// scheduleActor is who the ledger names for a scheduled read.
const scheduleActor = "flotillad"

// ReadSchedule is the schedule's memory: what each host's last scheduled read said (the ledger hears only of a change), and which
// hosts it has already warned about.
type ReadSchedule struct {
	Interval time.Duration
	Now      func() time.Time // tests; time.Now when unset

	mu     sync.Mutex
	ok     map[string]bool
	warned map[string]bool
}

func (sc *ReadSchedule) now() time.Time {
	if sc.Now != nil {
		return sc.Now()
	}
	return time.Now()
}

// scheduledAction is the host's read for the schedule: its reported allowlist's first read that takes no parameter, host.uptime first.
func scheduledAction(h store.Host) (string, bool) {
	var as []hostwire.AllowedAction
	if h.Allowlist == "" || json.Unmarshal([]byte(h.Allowlist), &as) != nil {
		return "", false
	}
	pick := ""
	for _, a := range as {
		if a.Class != "read" || strings.Contains(strings.Join(a.Argv, "\x00"), "{") {
			continue
		}
		if a.Name == "host.uptime" {
			return a.Name, true
		}
		if pick == "" {
			pick = a.Name
		}
	}
	return pick, pick != ""
}

// ScheduledReads runs one pass: each enrolled, unrevoked, connected host (a remote worker's link is not a host agent) whose newest read
// with a result is older than the interval, or that has none, is read once. The caller runs it on every tick and when a host connects;
// the store's record of the last read, not a timer, decides who is due, so a restart sends at most one read per host.
func (s *Server) ScheduledReads(ctx context.Context, sc *ReadSchedule) {
	if s.Exec == nil || s.Exec.Link == nil || s.Exec.Key == nil || sc.Interval <= 0 {
		return
	}
	hs, err := s.Store.Hosts(ctx)
	if err != nil {
		s.Log.Error("scheduled reads: the store", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, h := range hs {
		if h.RevokedAt != nil || h.EnrolledAt == nil || !h.Connected || hostca.WorkerIdentityRe.MatchString(h.Name) {
			continue
		}
		last, found, err := s.Store.LastHostRead(ctx, h.Name)
		if err != nil {
			s.Log.Error("scheduled reads: the store", "host", h.Name, "err", err)
			continue
		}
		if found && sc.now().Sub(last) < sc.Interval {
			continue
		}
		action, ok := scheduledAction(h)
		if !ok {
			sc.warnOnce(s, h.Name)
			continue
		}
		wg.Add(1)
		go func(host, action string) { // a host that never answers holds only itself for readWait
			defer wg.Done()
			s.scheduledRead(ctx, sc, host, action)
		}(h.Name, action)
	}
	wg.Wait()
}

func (sc *ReadSchedule) warnOnce(s *Server, host string) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.warned[host] {
		return
	}
	if sc.warned == nil {
		sc.warned = map[string]bool{}
	}
	sc.warned[host] = true
	s.Log.Warn("scheduled read: the host reports no read action without a parameter; its diagnose layer will read unknown", "host", host)
}

func (s *Server) scheduledRead(ctx context.Context, sc *ReadSchedule, host, action string) {
	out, err := s.sendHostRead(ctx, host, action, nil, "read-")
	if err != nil {
		s.Log.Error("scheduled read", "host", host, "action", action, "err", err)
		return
	}
	if out.Status == store.ExecNotSent { // the link dropped between the store's word and the send: no result, the next pass tries again
		return
	}
	ok := out.Status == hostexec.Done
	sc.mu.Lock()
	if sc.ok == nil {
		sc.ok = map[string]bool{}
	}
	was, seen := sc.ok[host]
	sc.ok[host] = ok
	sc.mu.Unlock()
	if seen && was == ok {
		return
	}
	detail := fmt.Sprintf("scheduled read %s on %s (execution %s): %s", action, host, out.ExecutionID, out.Status)
	if out.Detail != "" {
		detail += ": " + out.Detail
	}
	if err := s.Store.Event(ctx, scheduleActor, scheduleActor, "host.read", "host:"+host, detail); err != nil {
		s.Log.Error("scheduled read: recording the event", "host", host, "execution", out.ExecutionID, "err", err)
	}
	s.Log.Info("scheduled read", "host", host, "action", action, "execution", out.ExecutionID, "status", out.Status)
}
