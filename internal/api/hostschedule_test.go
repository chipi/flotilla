package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/store"
)

const scheduledAllowlist = `[{"name":"disk.usage","argv":["/bin/df","{path}"],"per_hour":30,"timeout":"10s","class":"read"},` +
	`{"name":"host.stat","argv":["/bin/stat"],"per_hour":30,"timeout":"10s","class":"read"},` +
	`{"name":"host.uptime","argv":["/usr/bin/uptime"],"per_hour":30,"timeout":"10s","class":"read"},` +
	`{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s","class":"write"}]`

// scheduledServer is a server with one enrolled, connected host, web1, and a link that answers reads.
func scheduledServer(t *testing.T, allowlist string) (*Server, *fakeLink, ed25519.PublicKey, *bytes.Buffer) {
	t.Helper()
	srv, ts, _ := hostServer(t)
	link := okRead()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	srv.Exec = &Executions{Link: link, Key: key, KeyID: "k1"}
	logs := &bytes.Buffer{}
	srv.Log = slog.New(slog.NewTextHandler(logs, nil))
	if _, err := enrol(t, srv, "web1", mint(t, ts, "web1"), "web1"); err != nil {
		t.Fatal(err)
	}
	connect(t, srv, "web1", allowlist, true)
	return srv, link, pub, logs
}

func connect(t *testing.T, srv *Server, host, allowlist string, up bool) {
	t.Helper()
	if err := srv.Store.RecordHostContact(context.Background(), store.HostContact{Host: host, Connected: up, ConnectedAt: time.Now(), LastContact: time.Now(),
		Allowlist: allowlist}); err != nil {
		t.Fatal(err)
	}
}

// RFC-0018 §10: flotillad reads each connected host once per interval, as itself, and says so in the ledger only when the outcome moves.
func TestScheduledReads(t *testing.T) {
	ctx := context.Background()
	srv, link, pub, _ := scheduledServer(t, scheduledAllowlist)
	clock := time.Now()
	sc := &ReadSchedule{Interval: time.Hour, Now: func() time.Time { return clock }}

	srv.ScheduledReads(ctx, sc)
	if link.count() != 1 {
		t.Fatalf("%d sent on the first pass, want 1", link.count())
	}
	e, _, err := envelope.Verify(link.sent[0], map[string]ed25519.PublicKey{"k1": pub}, "web1", time.Now())
	if err != nil || e.Approved != envelope.ApprovedRead || e.Action != "host.uptime" || e.CaseID != "" || !strings.HasPrefix(e.ID, "read-") {
		t.Fatalf("host.uptime is preferred and the id is read-…: %+v %v", e, err)
	}
	x, _ := srv.Store.HostExecution(ctx, e.ID)
	if x == nil || x.Approved != "read" || x.Status != hostexec.Done {
		t.Fatalf("host_executions: %+v", x)
	}
	ev, _ := srv.Store.LatestEvent(ctx, "host.read", "host:web1")
	if ev == nil || ev.Actor != "flotillad" || !strings.Contains(ev.Detail, "host.uptime") || !strings.Contains(ev.Detail, "done") {
		t.Fatalf("the first result is a ledger event by flotillad: %+v", ev)
	}

	srv.ScheduledReads(ctx, sc)
	if link.count() != 1 {
		t.Fatalf("a second pass inside the interval sent: %d", link.count())
	}
	clock = clock.Add(2 * time.Hour)
	srv.ScheduledReads(ctx, sc)
	if link.count() != 2 {
		t.Fatalf("a pass after the interval: %d sent, want 2", link.count())
	}
	events := func() int {
		n := 0
		es, _ := srv.Store.Events(ctx, 100)
		for _, e := range es {
			if e.Kind == "host.read" {
				n++
			}
		}
		return n
	}
	if events() != 1 {
		t.Fatalf("the same outcome again wrote %d events, want 1", events())
	}
	link.mu.Lock()
	link.result = hostexec.Result{Status: hostexec.Refused, Detail: "read_ceiling is off"}
	link.mu.Unlock()
	clock = clock.Add(2 * time.Hour)
	srv.ScheduledReads(ctx, sc)
	if events() != 2 {
		t.Fatalf("ok to not ok wrote %d events, want 2", events())
	}
	ev, _ = srv.Store.LatestEvent(ctx, "host.read", "host:web1")
	if !strings.Contains(ev.Detail, "read_ceiling is off") {
		t.Fatalf("the event: %+v", ev)
	}
}

// A read that ran lately, whoever asked, counts: a probe or a case's read spares flotillad's.
func TestScheduledReadSkipsAHostReadLately(t *testing.T) {
	ctx := context.Background()
	srv, link, _, _ := scheduledServer(t, scheduledAllowlist)
	if err := srv.Store.StartHostProbe(ctx, store.HostExecution{ID: "probe-1", Host: "web1", Action: "disk.usage", Envelope: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	srv.Store.EndHostExecution(ctx, "probe-1", hostexec.Done, 0, "", "", "")
	srv.ScheduledReads(ctx, &ReadSchedule{Interval: time.Hour})
	if link.count() != 0 {
		t.Fatalf("%d sent", link.count())
	}
}

func TestScheduledReadPicksTheFirstReadWithNoParameter(t *testing.T) {
	ctx := context.Background()
	srv, link, pub, _ := scheduledServer(t, strings.Replace(scheduledAllowlist, `{"name":"host.uptime","argv":["/usr/bin/uptime"],"per_hour":30,"timeout":"10s","class":"read"},`, "", 1))
	srv.ScheduledReads(ctx, &ReadSchedule{Interval: time.Hour})
	if link.count() != 1 {
		t.Fatalf("%d sent", link.count())
	}
	if e, _, _ := envelope.Verify(link.sent[0], map[string]ed25519.PublicKey{"k1": pub}, "web1", time.Now()); e.Action != "host.stat" {
		t.Fatalf("%+v: disk.usage takes a {path}, so host.stat", e)
	}
}

func TestScheduledReadNeverReadsWhatItShouldNot(t *testing.T) {
	ctx := context.Background()
	writesOnly := `[{"name":"disk.usage","argv":["/bin/df","{path}"],"per_hour":30,"timeout":"10s","class":"read"},` +
		`{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s","class":"write"}]`
	srv, link, _, logs := scheduledServer(t, writesOnly)
	sc := &ReadSchedule{Interval: time.Hour}
	srv.ScheduledReads(ctx, sc)
	srv.ScheduledReads(ctx, sc)
	if link.count() != 0 {
		t.Fatalf("a host with no parameterless read was sent %d", link.count())
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), "web1") {
		t.Fatalf("one WARN for the host, got %d:\n%s", n, logs)
	}

	srv, link, _, _ = scheduledServer(t, scheduledAllowlist)
	connect(t, srv, "web1", scheduledAllowlist, false)
	srv.ScheduledReads(ctx, &ReadSchedule{Interval: time.Hour})
	if link.count() != 0 {
		t.Fatalf("a host not connected was sent %d", link.count())
	}

	srv, link, _, _ = scheduledServer(t, scheduledAllowlist)
	if err := srv.Store.RevokeHost(ctx, "web1", "operator", "api"); err != nil {
		t.Fatal(err)
	}
	srv.ScheduledReads(ctx, &ReadSchedule{Interval: time.Hour})
	if link.count() != 0 {
		t.Fatalf("a revoked host was sent %d", link.count())
	}
}

// The host check reads the configured windows and the intermittent hosts (flotillad.yaml host_read_within, hosts_intermittent, host_offline_max).
func TestHostCheckResultsUsesTheConfiguredWindowsAndIntermittentHosts(t *testing.T) {
	ctx := context.Background()
	srv, _, _, _ := scheduledServer(t, scheduledAllowlist)
	if err := srv.Store.StartHostProbe(ctx, store.HostExecution{ID: "read-1", Host: "web1", Action: "host.uptime", Envelope: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	srv.Store.EndHostExecution(ctx, "read-1", hostexec.Done, 0, "", "", "")
	connect(t, srv, "web1", scheduledAllowlist, false)
	diagnose := func() string {
		rs, err := srv.HostCheckResults(ctx, "web1")
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(rs[0].Layers[1].Evidence)
	}
	if got := diagnose(); !strings.Contains(got, "not connected") {
		t.Fatalf("not intermittent: %s", got)
	}
	srv.HostsIntermittent = map[string]bool{"web1": true}
	if got := diagnose(); !strings.Contains(got, "offline (intermittent) since") {
		t.Fatalf("intermittent: %s", got)
	}
	srv.HostOfflineMax = time.Nanosecond
	time.Sleep(time.Millisecond)
	if got := diagnose(); !strings.Contains(got, "offline (intermittent) for over") {
		t.Fatalf("host_offline_max: %s", got)
	}
	srv.HostReadWithin = time.Nanosecond
	connect(t, srv, "web1", scheduledAllowlist, true)
	if got := diagnose(); !strings.Contains(got, "is over") {
		t.Fatalf("host_read_within: %s", got)
	}
}
