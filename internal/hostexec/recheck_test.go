package hostexec

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/hostaudit"
	"github.com/chipi/flotilla/internal/hostcfg"
)

// The agent resolves a read's command and paths again just before it runs: a command swapped for a link out of the
// system directories since the config loaded is refused, and the refusal is in the audit log.
func TestReadIsRecheckedBeforeItRuns(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "df")
	if err := os.WriteFile(bin, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	old, oldTrusted := hostcfg.ReadToolDirs, hostcfg.ReadPathTrusted
	hostcfg.ReadToolDirs = append(append([]string(nil), old...), real)
	hostcfg.ReadPathTrusted = hostcfg.TrustForTest(oldTrusted, real)
	t.Cleanup(func() { hostcfg.ReadToolDirs, hostcfg.ReadPathTrusted = old, oldTrusted })
	argv, _ := json.Marshal([]string{bin, "-h"})
	pub := base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	c, err := hostcfg.Parse([]byte(`{"host": "host-01", "user": "_flotilla", "ceiling": "propose", "read_ceiling": "auto",
	  "signing_keys": {"k1": "` + pub + `"},
	  "actions": {"disk.usage": {"class": "read", "argv": ` + string(argv) + `, "params": {}, "per_hour": 5, "timeout": "5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	db, _, err := Open(filepath.Join(dir, "host.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	auditPath := filepath.Join(dir, "audit.jsonl")
	audit, err := hostaudit.Open(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() })
	run := &fakeRun{out: "ok"}
	x := New(db, audit, c, run, fakeCheck{holds: true})
	x.Now = func() time.Time { return now.Add(time.Minute) }
	if r := x.Handle(context.Background(), sign(t, readExe("rc1", "disk.usage", map[string]string{}))); r.Status != Done {
		t.Fatalf("an unchanged command: %+v", r)
	}
	outside := filepath.Join(t.TempDir(), "df")
	if err := os.WriteFile(outside, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, bin); err != nil {
		t.Fatal(err)
	}
	n := len(run.calls)
	r := x.Handle(context.Background(), sign(t, readExe("rc2", "disk.usage", map[string]string{})))
	if r.Status != Refused || !strings.Contains(r.Detail, "outside the system directories") {
		t.Fatalf("a swapped command: %+v", r)
	}
	if len(run.calls) != n {
		t.Fatalf("a swapped command ran: %v", run.calls)
	}
	b, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(b), "outside the system directories") {
		t.Fatalf("the refusal is not in the audit log: %v %s", err, b)
	}
}
