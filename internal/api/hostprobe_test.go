package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §10: an operator's probe read runs one read action on a host, with no case, and leaves an execution and a host.probe event.
func TestHostProbe(t *testing.T) {
	ctx := context.Background()
	srv, ts, _ := hostServer(t)
	link := okRead()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	srv.Exec = &Executions{Link: link, Key: key, KeyID: "k1"}
	if _, err := enrol(t, srv, "backup-01", mint(t, ts, "backup-01"), "backup-01"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Store.RecordHostContact(ctx, store.HostContact{Host: "backup-01", Connected: true, ConnectedAt: time.Now(), LastContact: time.Now(),
		Allowlist: `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s","class":"read"},` +
			`{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s","class":"write"}]`}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/hosts/backup-01/probe"
	// only an operator: an agent, a worker's token and no token are refused, and nothing is sent
	for who, tk := range map[string]string{"agent": agentTok, "none": "", "worker": workerTok} {
		if code, _ := call(t, ts, "POST", path, tk, `{"action":"disk.usage"}`); code != 401 && code != 403 {
			t.Errorf("%s: %d", who, code)
		}
	}
	// a write, an action the host does not list, an unknown host and a bad name are refused before anything is sent
	for body, want := range map[string]int{`{"action":"disk.cleanup_known"}`: 403, `{"action":"gpu.status"}`: 404, `{"action":"Disk usage"}`: 400} {
		if code, out := call(t, ts, "POST", path, opTok, body); code != want {
			t.Errorf("%s: %d %v, want %d", body, code, out, want)
		}
	}
	if code, _ := call(t, ts, "POST", "/v1/hosts/nohost/probe", opTok, `{"action":"disk.usage"}`); code != 404 {
		t.Errorf("an unknown host: %d", code)
	}
	if link.count() != 0 {
		t.Fatalf("%d sent before the good probe", link.count())
	}
	code, out := call(t, ts, "POST", path, opTok, `{"action":"disk.usage"}`)
	if code != 200 || out["status"] != "done" || out["output"] != "Filesystem Size" {
		t.Fatalf("%d %v", code, out)
	}
	e, _, err := envelope.Verify(link.sent[0], map[string]ed25519.PublicKey{"k1": pub}, "backup-01", time.Now())
	if err != nil || e.Approved != envelope.ApprovedRead || e.Action != "disk.usage" || e.CaseID != "" || !strings.HasPrefix(e.ID, "probe-") {
		t.Fatalf("%+v %v", e, err)
	}
	x, _ := srv.Store.HostExecution(ctx, out["execution_id"].(string))
	if x == nil || x.Approved != "read" || x.Status != hostexec.Done || x.CaseID != "" || x.OutputSHA256 != strings.Repeat("a", 64) {
		t.Fatalf("host_executions: %+v", x)
	}
	ev, _ := srv.Store.LatestEvent(ctx, "host.probe", "host:backup-01")
	if ev == nil || !strings.Contains(ev.Detail, "probe read disk.usage on backup-01") || ev.Actor == "" {
		t.Fatalf("the event: %+v", ev)
	}
	// the probe is the host's last read: diagnose passes on it
	rs, err := srv.HostCheckResults(ctx, "backup-01")
	if err != nil || !strings.Contains(rs[0].Layers[1].Evidence[len(rs[0].Layers[1].Evidence)-1].Text, "the last read (disk.usage "+x.ID) {
		t.Fatalf("%+v %v", rs, err)
	}
}

// A probe flotillad sent and never heard back from has no case to escalate at the next start.
func TestARecoveredProbeEscalatesNoCase(t *testing.T) {
	ctx := context.Background()
	srv, _, _ := hostServer(t)
	if err := srv.Store.StartHostProbe(ctx, store.HostExecution{ID: "probe-1", Host: "backup-01", Action: "disk.usage", Envelope: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RecoverExecutions(ctx); err != nil {
		t.Fatal(err)
	}
	if x, _ := srv.Store.HostExecution(ctx, "probe-1"); x == nil || x.Status != hostexec.Unknown {
		t.Fatalf("%+v", x)
	}
}
