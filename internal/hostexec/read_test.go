package hostexec

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostaudit"
	"github.com/chipi/flotilla/internal/hostcfg"
)

// readConfig is a host with one write (backup.rerun) and two reads, one with an enum; readCeiling "" leaves it out.
func readConfig(t *testing.T, readCeiling string) *hostcfg.Config {
	t.Helper()
	pub := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	rc := ""
	if readCeiling != "" {
		rc = `"read_ceiling": "` + readCeiling + `",`
	}
	c, err := hostcfg.Parse([]byte(`{"host": "host-01", "user": "_flotilla", "ceiling": "propose", ` + rc + `
	  "signing_keys": {"k1": "` + pub + `"},
	  "actions": {
	    "backup.rerun": {
	      "argv": ["/usr/bin/sudo", "-n", "/bin/launchctl", "kickstart", "system/com.example.db-backup"],
	      "params": {"host": {"kind": "this_host"}}, "per_hour": 2, "timeout": "1s"},
	    "disk.usage": {"class": "read", "argv": ["/usr/bin/df", "-h"], "params": {}, "per_hour": 2, "timeout": "5s"},
	    "disk.top": {"class": "read", "argv": ["/usr/bin/du", "-sh", "{dir}"],
	      "params": {"dir": {"kind": "enum", "values": ["/var", "/srv"]}}, "per_hour": 5, "timeout": "5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func readSetup(t *testing.T, readCeiling string) (*Executor, *fakeRun) {
	x, run, _ := readSetupDir(t, readCeiling)
	return x, run
}

func readSetupDir(t *testing.T, readCeiling string) (*Executor, *fakeRun, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "host.db")
	db, _, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	audit, err := hostaudit.Open(filepath.Join(filepath.Dir(path), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	run := &fakeRun{out: "Filesystem Size"}
	x := New(db, audit, readConfig(t, readCeiling), run, fakeCheck{holds: true})
	x.Now = func() time.Time { return now.Add(time.Minute) }
	return x, run, dir
}

func readExe(id, action string, params map[string]string) envelope.Execution {
	return envelope.Execution{ID: id, CaseID: "case-1", Host: "host-01", Action: action, Params: params,
		Approved: envelope.ApprovedRead, SignedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
}

func TestReadRefusedAtCeilingOff(t *testing.T) {
	for _, rc := range []string{"", "off"} {
		x, run := readSetup(t, rc)
		r := x.Handle(context.Background(), sign(t, readExe("r1", "disk.usage", map[string]string{})))
		if r.Status != Refused || !strings.Contains(r.Detail, "read_ceiling is off") {
			t.Fatalf("read_ceiling %q: %+v", rc, r)
		}
		if len(run.calls) != 0 {
			t.Fatalf("read_ceiling %q ran %v", rc, run.calls)
		}
	}
}

func TestReadRunsAtCeilingAuto(t *testing.T) {
	x, run, dir := readSetupDir(t, "auto")
	r := x.Handle(context.Background(), sign(t, readExe("r1", "disk.top", map[string]string{"dir": "/srv"})))
	if r.Status != Done || r.Output != "Filesystem Size" || r.OutputSHA == "" {
		t.Fatalf("%+v", r)
	}
	if len(run.calls) != 1 || strings.Join(run.calls[0], " ") != "/usr/bin/du -sh /srv" {
		t.Fatalf("ran %v", run.calls)
	}
	// logged like any execution: started and ended, with the read's approval
	body, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var e hostaudit.Entry
		json.Unmarshal([]byte(line), &e)
		if e.ExecutionID == "r1" && e.Approved == envelope.ApprovedRead {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d audit lines for the read, want started and result:\n%s", n, body)
	}
}

func TestReadParamOutsideEnumRefused(t *testing.T) {
	x, run := readSetup(t, "auto")
	r := x.Handle(context.Background(), sign(t, readExe("r1", "disk.top", map[string]string{"dir": "/etc"})))
	if r.Status != Refused || len(run.calls) != 0 {
		t.Fatalf("%+v ran %v", r, run.calls)
	}
}

// The class is the host's: a compromised flotillad cannot pass a write off as a read, or run a read as a write.
func TestClassIsTheHosts(t *testing.T) {
	x, run := readSetup(t, "auto")
	w := readExe("w1", "backup.rerun", map[string]string{"host": "host-01"})
	if r := x.Handle(context.Background(), sign(t, w)); r.Status != Refused || !strings.Contains(r.Detail, "is not a read here") {
		t.Fatalf("a write sent as a read: %+v", r)
	}
	rd := readExe("r2", "disk.usage", map[string]string{})
	rd.Approved = "auto"
	if r := x.Handle(context.Background(), sign(t, rd)); r.Status != Refused || !strings.Contains(r.Detail, "runs only as a read") {
		t.Fatalf("a read sent as an approved write: %+v", r)
	}
	if len(run.calls) != 0 {
		t.Fatalf("ran %v", run.calls)
	}
}

func TestReadRateLimit(t *testing.T) {
	x, run := readSetup(t, "auto")
	for i, id := range []string{"a", "b", "c"} {
		r := x.Handle(context.Background(), sign(t, readExe(id, "disk.usage", map[string]string{})))
		if i < 2 && r.Status != Done {
			t.Fatalf("read %d under the limit: %+v", i, r)
		}
		if i == 2 && (r.Status != Refused || !strings.Contains(r.Detail, "its limit")) {
			t.Fatalf("the third in an hour (limit 2): %+v", r)
		}
	}
	if len(run.calls) != 2 {
		t.Fatalf("%d runs, want 2", len(run.calls))
	}
	// a write's count and a read's are per action
	if r := x.Handle(context.Background(), sign(t, readExe("d", "disk.top", map[string]string{"dir": "/var"}))); r.Status != Done {
		t.Fatalf("another read: %+v", r)
	}
}

func TestReadOutputCapAndSHA(t *testing.T) {
	x, run := readSetup(t, "auto")
	run.out = strings.Repeat("x", OutputMax+500)
	r := x.Handle(context.Background(), sign(t, readExe("r1", "disk.usage", map[string]string{})))
	if r.Status != Done || len(r.Output) != OutputMax || len(r.OutputSHA) != 64 {
		t.Fatalf("status %s, %d bytes, sha %q", r.Status, len(r.Output), r.OutputSHA)
	}
}

// An agent whose own user is root-equivalent runs no read, whatever the config and flotillad say.
func TestReadsBlocked(t *testing.T) {
	x, run := readSetup(t, "auto")
	x.ReadsBlocked = "the agent's user is in [docker], which is root-equivalent"
	r := x.Handle(context.Background(), sign(t, readExe("r1", "disk.usage", map[string]string{})))
	if r.Status != Refused || !strings.Contains(r.Detail, "root-equivalent") || len(run.calls) != 0 {
		t.Fatalf("%+v ran %v", r, run.calls)
	}
	// a write is not a read: the block does not touch it
	w := exe("w1")
	if r := x.Handle(context.Background(), sign(t, w)); r.Status != Done {
		t.Fatalf("a write: %+v", r)
	}
}

func TestRootEquivalentOf(t *testing.T) {
	names := map[string]string{"1": "flotilla", "2": "docker", "3": "disk", "4": "users"}
	look := func(id string) (string, error) { return names[id], nil }
	got, err := rootEquivalentOf([]string{"1", "2", "3", "4"}, look)
	if err != nil || strings.Join(got, ",") != "disk,docker" {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := rootEquivalentOf([]string{"1", "4"}, look); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	// a group that cannot be named is an error, never "clear"
	if _, err := rootEquivalentOf([]string{"9"}, func(string) (string, error) { return "", errors.New("no such group") }); err == nil {
		t.Fatal("an unreadable group was clear")
	}
}
