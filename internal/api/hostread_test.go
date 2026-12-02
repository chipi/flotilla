package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/cases"
	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/runtoken"
	"github.com/chipi/flotilla/internal/sched"
	"github.com/chipi/flotilla/internal/spec"
	"github.com/chipi/flotilla/internal/store"
)

// readServer is a worker listener whose triage/cycle routine is the failed_backup cases' acting routine and declares
// two host reads; the token it returns is one of that routine's runs.
func readServer(t *testing.T, link HostSender) (*httptest.Server, *Server, string, ed25519.PublicKey) {
	t.Helper()
	srv := newServer(t, func(j *spec.Routine) {
		j.Autonomy = "propose"
		j.Trigger.Case = &spec.CaseTrigger{Kind: "failed_backup"}
		j.Run.Command = "env HOST_READS=disk.usage,disk.top python3 /opt/flotilla/ops/sop_investigate.py"
	})
	reg := runtoken.New()
	srv.RunTokens = reg
	ts := httptest.NewServer(srv.WorkerHandler())
	t.Cleanup(ts.Close)
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	srv.Exec = &Executions{Link: link, Key: key, KeyID: "k1"}
	return ts, srv, issue(t, reg, runtoken.Run{ID: "run-1"}), pub
}

func okRead() *fakeLink {
	return &fakeLink{result: hostexec.Result{Status: hostexec.Done, Output: "Filesystem Size", OutputSHA: strings.Repeat("a", 64)}}
}

func plansOf(t *testing.T, s *Server, id string) int {
	t.Helper()
	ps, err := s.Store.Plans(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return len(ps)
}

func TestHostReadNoPlanLedgerWithActor(t *testing.T) {
	link := okRead()
	ts, srv, tok, pub := readServer(t, link)
	id := readCase(t, srv, "r1")
	code, out := call(t, ts, "POST", "/v1/cases/"+id+"/host-read", tok, `{"host":"backup-01","action":"disk.usage"}`)
	if code != 200 || out["status"] != "done" || out["output"] != "Filesystem Size" {
		t.Fatalf("%d %v", code, out)
	}
	if plansOf(t, srv, id) != 0 {
		t.Fatal("a read made a plan")
	}
	if cs := caseStatus(t, srv, id); cs.Status != cases.Planned {
		t.Fatalf("a read moved the case to %s", cs.Status)
	}
	if link.count() != 1 {
		t.Fatalf("%d sent", link.count())
	}
	e, _, err := envelope.Verify(link.sent[0], map[string]ed25519.PublicKey{"k1": pub}, "backup-01", time.Now())
	if err != nil || e.Approved != envelope.ApprovedRead || e.Action != "disk.usage" || e.PlanHash != "" || e.CaseID != id {
		t.Fatalf("%+v %v", e, err)
	}
	evs, _ := srv.Store.CaseEvents(context.Background(), id)
	var found *store.CaseEvent
	for i := range evs {
		if evs[i].Kind == "host.read" {
			found = &evs[i]
		}
	}
	if found == nil || found.Actor != "triage/cycle" || !strings.Contains(found.Detail, "disk.usage on backup-01") ||
		!strings.Contains(found.Detail, strings.Repeat("a", 64)) {
		t.Fatalf("the timeline: %+v", evs)
	}
	x, _ := srv.Store.HostExecution(context.Background(), out["execution_id"].(string))
	if x == nil || x.Approved != "read" || x.Status != hostexec.Done || x.PlanID != 0 {
		t.Fatalf("host_executions: %+v", x)
	}
	if n, _ := srv.Store.CountHostReads(context.Background(), id); n != 1 {
		t.Fatalf("%d reads counted", n)
	}
}

func TestHostReadRefusals(t *testing.T) {
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := readCase(t, srv, "r2")
	path := "/v1/cases/" + id + "/host-read"
	for what, tc := range map[string]struct {
		body string
		code int
	}{
		"another host":      {`{"host":"other-01","action":"disk.usage"}`, 403},
		"a registry write":  {`{"action":"backup.rerun","params":{"host":"backup-01"}}`, 403},
		"a bad action name": {`{"action":"df; rm -rf /"}`, 400},
		"a free-text param": {`{"action":"disk.top","params":{"dir":"/var; id"}}`, 400},
		"too many params":   {`{"action":"disk.top","params":{"a":"1","b":"1","c":"1","d":"1","e":"1"}}`, 400},
	} {
		if code, out := call(t, ts, "POST", path, tok, tc.body); code != tc.code {
			t.Errorf("%s: %d %v, want %d", what, code, out, tc.code)
		}
	}
	k := store.Key{Kind: "target", Value: "x/repo:a/b"}
	other, _, _ := srv.Store.OpenCase(context.Background(), store.NewCase{Kind: "x", Target: "repo:a/b", Keys: []store.Key{k}, Canonical: k}, "t", "")
	if code, _ := call(t, ts, "POST", "/v1/cases/"+other+"/host-read", tok, `{"action":"disk.usage"}`); code != 409 && code != 403 {
		t.Errorf("a case with no host: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/v1/cases/nope/host-read", tok, `{"action":"disk.usage"}`); code != 404 {
		t.Errorf("no such case: %d", code)
	}
	if link.count() != 0 {
		t.Fatalf("%d sent for refused reads", link.count())
	}
}

// Only a worker's run reaches it: no operator, no agent (MCP's caller), no anonymous caller, no worker-wide token,
// no shadow run.
func TestHostReadWhoMay(t *testing.T) {
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := readCase(t, srv, "r3")
	path := "/v1/cases/" + id + "/host-read"
	body := `{"action":"disk.usage"}`
	for who, tk := range map[string]string{"operator": opTok, "agent": agentTok, "none": "", "the worker's own token": workerTok} {
		if code, _ := call(t, ts, "POST", path, tk, body); code != 401 && code != 403 {
			t.Errorf("%s: %d", who, code)
		}
	}
	shadow := issue(t, srv.RunTokens, runtoken.Run{ID: "run-s", Shadow: true, InputKey: "run-1"})
	if code, _ := call(t, ts, "POST", path, shadow, body); code != 403 {
		t.Errorf("a shadow run: %d", code)
	}
	if code, _ := call(t, ts, "POST", path, tok, body); code != 200 {
		t.Errorf("the case's own routine: %d", code)
	}
	if link.count() != 1 {
		t.Fatalf("%d sent", link.count())
	}
}

// readCase is a planned failed_backup case of the routine's own fleet (triage), opened by that fleet's detector.
func readCase(t *testing.T, s *Server, key string) string {
	t.Helper()
	ctx := context.Background()
	k := store.Key{Kind: "target", Value: "failed_backup/host:backup-01" + key}
	id, _, err := s.Store.OpenCase(ctx, store.NewCase{Kind: "failed_backup", Target: "host:backup-01", Keys: []store.Key{k}, Canonical: k}, "triage/detector", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Store.MoveCase(ctx, id, cases.HandedOver, cases.ByDetector, "", "triage/detector", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.MoveCase(ctx, id, cases.Planned, cases.ByAct, "", "triage/cycle", "run "); err != nil {
		t.Fatal(err)
	}
	return id
}

// M1 residual: the run's routine is of the case's own fleet: a case another fleet opened is not its to read for.
func TestHostReadIsBoundToTheCasesFleet(t *testing.T) {
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := plannedCase(t, srv, "r9", "") // opened by ops/backup-monitor
	if c, err := srv.Store.Case(context.Background(), id); err != nil || c.Fleet != "ops" {
		t.Fatalf("the case's fleet %q: %v", c.Fleet, err)
	}
	if code, out := call(t, ts, "POST", "/v1/cases/"+id+"/host-read", tok, `{"action":"disk.usage"}`); code != 403 {
		t.Errorf("a case of another fleet: %d %v", code, out)
	}
	if link.count() != 0 {
		t.Fatalf("%d sent", link.count())
	}
}

// M1: a run reads only for a case its routine acts on, only what its routine declares, and only while its routine
// may run.
func TestHostReadIsBoundToTheCasesRoutine(t *testing.T) {
	ctx := context.Background()
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := readCase(t, srv, "r6")
	path := "/v1/cases/" + id + "/host-read"
	body := `{"action":"disk.usage"}`
	otherRun := issue(t, srv.RunTokens, runtoken.Run{ID: "run-2", Routine: "triage/other", Worker: "triage"})
	if code, out := call(t, ts, "POST", path, otherRun, body); code != 403 {
		t.Errorf("a run of another routine: %d %v", code, out)
	}
	if code, out := call(t, ts, "POST", path, tok, `{"action":"disk.wipe"}`); code != 403 {
		t.Errorf("an action the routine does not declare: %d %v", code, out)
	}
	// a case of another kind is not this routine's
	k := store.Key{Kind: "target", Value: "svc_down/host:web-01"}
	svc, _, _ := srv.Store.OpenCase(ctx, store.NewCase{Kind: "svc_down", Target: "host:web-01", Keys: []store.Key{k}, Canonical: k}, "t", "")
	if code, out := call(t, ts, "POST", "/v1/cases/"+svc+"/host-read", tok, body); code != 403 {
		t.Errorf("a case of another kind: %d %v", code, out)
	}
	if link.count() != 0 {
		t.Fatalf("%d sent for refused reads", link.count())
	}
	// held: the fleet stopped, the routine paused, the installation frozen, the routine's autonomy at record
	for what, hold := range map[string][3]string{
		"fleet stopped":   {"triage", sched.KeyStop, "1"},
		"routine paused":  {"triage/cycle", sched.KeyPaused, "1"},
		"frozen":          {sched.FreezeSubject, sched.KeyFrozen, "1"},
		"autonomy record": {"triage/cycle", sched.KeyAutonomy, "record"},
	} {
		if err := srv.Store.SetControl(ctx, hold[0], hold[1], hold[2], "test", "test"); err != nil {
			t.Fatal(err)
		}
		if code, out := call(t, ts, "POST", path, tok, body); code != 403 && code != 409 {
			t.Errorf("%s: %d %v", what, code, out)
		}
		undo := "0"
		if hold[1] == sched.KeyAutonomy {
			undo = "propose"
		}
		if err := srv.Store.SetControl(ctx, hold[0], hold[1], undo, "test", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if link.count() != 0 {
		t.Fatalf("%d sent while held", link.count())
	}
	if code, out := call(t, ts, "POST", path, tok, body); code != 200 {
		t.Fatalf("released: %d %v", code, out)
	}
}

func TestHostReadPerCaseLimit(t *testing.T) {
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := readCase(t, srv, "r4")
	path := "/v1/cases/" + id + "/host-read"
	for i := 0; i < MaxReadsPerCase; i++ {
		if code, out := call(t, ts, "POST", path, tok, `{"action":"disk.usage"}`); code != 200 {
			t.Fatalf("read %d: %d %v", i, code, out)
		}
	}
	if code, _ := call(t, ts, "POST", path, tok, `{"action":"disk.usage"}`); code != 429 {
		t.Fatalf("over the case's limit: %d", code)
	}
}

// M3: the count and the insert are one step, so concurrent reads cannot pass the case's limit.
func TestHostReadLimitHoldsUnderConcurrency(t *testing.T) {
	link := okRead()
	_, srv, _, _ := readServer(t, link)
	id := readCase(t, srv, "r7")
	c := Caller{Name: "worker:triage", Role: RoleRun, Run: &runtoken.Run{ID: "run-1", Routine: "triage/cycle", Version: 1, Worker: "triage"}}
	var ok, over atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 3*MaxReadsPerCase; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := srv.HostRead(context.Background(), c, id, HostReadRequest{Action: "disk.usage"})
			switch p := AsProblem(err); {
			case err == nil:
				ok.Add(1)
			case p != nil && p.Code == 429:
				over.Add(1)
			default:
				t.Errorf("%v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != MaxReadsPerCase || over.Load() != 2*MaxReadsPerCase {
		t.Fatalf("%d ran, %d refused; want %d and %d", ok.Load(), over.Load(), MaxReadsPerCase, 2*MaxReadsPerCase)
	}
	if n, _ := srv.Store.CountHostReads(context.Background(), id); n != MaxReadsPerCase {
		t.Fatalf("%d recorded", n)
	}
}

func TestHostReadHostRefusalIsReported(t *testing.T) {
	link := &fakeLink{result: hostexec.Result{Status: hostexec.Refused, Detail: "this host runs no reads (its read_ceiling is off)"}}
	ts, srv, tok, _ := readServer(t, link)
	id := readCase(t, srv, "r5")
	code, out := call(t, ts, "POST", "/v1/cases/"+id+"/host-read", tok, `{"action":"disk.usage"}`)
	if code != 200 || out["status"] != "refused" || !strings.Contains(out["detail"].(string), "read_ceiling") {
		t.Fatalf("%d %v", code, out)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "output\"") {
		t.Fatalf("output on a refusal: %s", b)
	}
}

// closeLink answers like fakeLink, and closes the store as it does: what the host did is then not recordable.
type closeLink struct {
	fakeLink
	st *store.Store
}

func (c *closeLink) Execute(ctx context.Context, host, id string, env []byte, timeout time.Duration) (hostexec.Result, error) {
	r, err := c.fakeLink.Execute(ctx, host, id, env, timeout)
	c.st.Close()
	return r, err
}

// L1: a read the ledger cannot record is not reported as done.
func TestHostReadFailsWhenTheLedgerCannotBeWritten(t *testing.T) {
	link := &closeLink{fakeLink: fakeLink{result: hostexec.Result{Status: hostexec.Done, Output: "x", OutputSHA: strings.Repeat("a", 64)}}}
	_, srv, _, _ := readServer(t, link)
	link.st = srv.Store
	id := readCase(t, srv, "r8")
	c := Caller{Name: "worker:triage", Role: RoleRun, Run: &runtoken.Run{ID: "run-1", Routine: "triage/cycle", Version: 1, Worker: "triage"}}
	if res, err := srv.HostRead(context.Background(), c, id, HostReadRequest{Action: "disk.usage"}); err == nil {
		t.Fatalf("answered %+v although the ledger could not be written", res)
	}
}
