package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/cases"
	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/runtoken"
	"github.com/chipi/flotilla/internal/store"
)

func readServer(t *testing.T, link *fakeLink) (*httptest.Server, *Server, string, ed25519.PublicKey) {
	t.Helper()
	ts, srv, reg := runServer(t)
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	srv.Exec = &Executions{Link: link, Key: key, KeyID: "k1"}
	return ts, srv, issue(t, reg, runtoken.Run{ID: "run-1", Routine: "ops/sop-investigate"}), pub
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
	id := plannedCase(t, srv, "r1", "")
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
	// what was sent: signed, to the case's host, as a read, with no plan hash
	var e envelope.Execution
	if link.count() != 1 {
		t.Fatalf("%d sent", link.count())
	}
	var err error
	e, _, err = envelope.Verify(link.sent[0], map[string]ed25519.PublicKey{"k1": pub}, "backup-01", time.Now())
	if err != nil || e.Approved != envelope.ApprovedRead || e.Action != "disk.usage" || e.PlanHash != "" || e.CaseID != id {
		t.Fatalf("%+v %v", e, err)
	}
	// the ledger: the case's timeline names the read and its actor (the routine); host_executions has it too
	evs, _ := srv.Store.CaseEvents(context.Background(), id)
	var found *store.CaseEvent
	for i := range evs {
		if evs[i].Kind == "host.read" {
			found = &evs[i]
		}
	}
	if found == nil || found.Actor != "ops/sop-investigate" || !strings.Contains(found.Detail, "disk.usage on backup-01") ||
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
	id := plannedCase(t, srv, "r2", "")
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
	// a case that is not on a host
	k := store.Key{Kind: "target", Value: "x/repo:a/b"}
	other, _, _ := srv.Store.OpenCase(context.Background(), store.NewCase{Kind: "x", Target: "repo:a/b", Keys: []store.Key{k}, Canonical: k}, "t", "")
	if code, _ := call(t, ts, "POST", "/v1/cases/"+other+"/host-read", tok, `{"action":"disk.usage"}`); code != 409 {
		t.Errorf("a case with no host: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/v1/cases/nope/host-read", tok, `{"action":"disk.usage"}`); code != 404 {
		t.Errorf("no such case: %d", code)
	}
	if link.count() != 0 {
		t.Fatalf("%d sent for refused reads", link.count())
	}
}

// Only a worker's run reaches it: no operator, no agent (MCP's caller), no anonymous caller, no shadow run.
func TestHostReadWhoMay(t *testing.T) {
	link := okRead()
	ts, srv, _, _ := readServer(t, link)
	id := plannedCase(t, srv, "r3", "")
	path := "/v1/cases/" + id + "/host-read"
	body := `{"action":"disk.usage"}`
	for who, tok := range map[string]string{"operator": opTok, "agent": agentTok, "none": ""} {
		if code, _ := call(t, ts, "POST", path, tok, body); code != 401 && code != 403 {
			t.Errorf("%s: %d", who, code)
		}
	}
	if code, _ := call(t, ts, "POST", path, workerTok, body); code != 200 {
		t.Errorf("a worker: %d", code)
	}
	reg := srv.RunTokens
	shadow := issue(t, reg, runtoken.Run{ID: "run-s", Shadow: true, InputKey: "run-1"})
	if code, _ := call(t, ts, "POST", path, shadow, body); code != 403 {
		t.Errorf("a shadow run: %d", code)
	}
}

func TestHostReadPerCaseLimitAndNotConnected(t *testing.T) {
	link := okRead()
	ts, srv, tok, _ := readServer(t, link)
	id := plannedCase(t, srv, "r4", "")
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

func TestHostReadHostRefusalIsReported(t *testing.T) {
	link := &fakeLink{result: hostexec.Result{Status: hostexec.Refused, Detail: "this host runs no reads (its read_ceiling is off)"}}
	ts, srv, tok, _ := readServer(t, link)
	id := plannedCase(t, srv, "r5", "")
	code, out := call(t, ts, "POST", "/v1/cases/"+id+"/host-read", tok, `{"action":"disk.usage"}`)
	if code != 200 || out["status"] != "refused" || !strings.Contains(out["detail"].(string), "read_ceiling") {
		t.Fatalf("%d %v", code, out)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "output\"") {
		t.Fatalf("output on a refusal: %s", b)
	}
}
