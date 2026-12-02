package hostexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func names(m map[string]string) func(string) (string, error) {
	return func(id string) (string, error) {
		if n, ok := m[id]; ok {
			return n, nil
		}
		return "", errors.New("no such group")
	}
}

func TestBlockedReason(t *testing.T) {
	g := names(map[string]string{"1": "flotilla", "2": "docker", "3": "incus-admin", "4": "admin", "5": "users", "6": "root", "7": "libvirt", "8": "kvm"})
	for what, tc := range map[string]struct {
		goos, user string
		euid       int
		gids       []string
		blocked    bool
	}{
		"clean linux":                  {"linux", "flotilla", 1001, []string{"1", "5"}, false},
		"euid 0":                       {"linux", "flotilla", 0, []string{"1"}, true},
		"another user":                 {"linux", "someone", 1001, []string{"1"}, true},
		"docker group":                 {"linux", "flotilla", 1001, []string{"1", "2"}, true},
		"incus-admin":                  {"linux", "flotilla", 1001, []string{"1", "3"}, true},
		"libvirt":                      {"linux", "flotilla", 1001, []string{"7"}, true},
		"kvm":                          {"linux", "flotilla", 1001, []string{"8"}, true},
		"root group":                   {"linux", "flotilla", 1001, []string{"6"}, true},
		"admin is no group on linux":   {"linux", "flotilla", 1001, []string{"4"}, false},
		"admin on darwin":              {"darwin", "flotilla", 1001, []string{"4"}, true},
		"docker is no group on darwin": {"darwin", "flotilla", 1001, []string{"2"}, false},
		"a group that has no name":     {"linux", "flotilla", 1001, []string{"1", "99"}, true},
	} {
		got := blockedReason(tc.goos, tc.euid, tc.user, "flotilla", tc.gids, g)
		if (got != "") != tc.blocked {
			t.Errorf("%s: %q", what, got)
		}
	}
}

// The guard is asked before every read, not once at start: a user put into docker after the agent started stops its reads.
func TestReadsGuardIsAskedEveryTime(t *testing.T) {
	x, run := readSetup(t, "auto")
	reason := ""
	x.ReadsGuard = func() string { return reason }
	read := func(id string) Result {
		return x.Handle(context.Background(), sign(t, readExe(id, "disk.usage", map[string]string{})))
	}
	if r := read("a"); r.Status != Done {
		t.Fatalf("%+v", r)
	}
	reason = "the agent's user is in [docker]"
	if r := read("b"); r.Status != Refused || !strings.Contains(r.Detail, "[docker]") {
		t.Fatalf("%+v", r)
	}
	if len(run.calls) != 1 {
		t.Fatalf("%d runs", len(run.calls))
	}
}

// All reads of a host share one hourly cap, whatever each action's own limit.
func TestReadsPerHourAcrossActions(t *testing.T) {
	x, run := readSetup(t, "auto")
	x.Cfg.ReadsPerHour = 3
	for i, tc := range []struct{ id, action string }{{"a", "disk.usage"}, {"b", "disk.top"}, {"c", "disk.usage"}, {"d", "disk.top"}} {
		params := map[string]string{}
		if tc.action == "disk.top" {
			params["dir"] = "/var"
		}
		r := x.Handle(context.Background(), sign(t, readExe(tc.id, tc.action, params)))
		if i < 3 && r.Status != Done {
			t.Fatalf("read %d: %+v", i, r)
		}
		if i == 3 && (r.Status != Refused || !strings.Contains(r.Detail, "reads in the last hour")) {
			t.Fatalf("the fourth: %+v", r)
		}
	}
	if len(run.calls) != 3 {
		t.Fatalf("%d runs", len(run.calls))
	}
}

// A runner that keeps the tail and the hash itself: the executor uses its hash, which covers the whole stream.
type cappedRun struct{ fakeRun }

func (c *cappedRun) RunCapped(ctx context.Context, argv []string, timeout time.Duration) (int, []byte, string, bool, error) {
	return 0, []byte("tail"), strings.Repeat("b", 64), false, nil
}

func TestExecutorUsesTheCappedRunnersHash(t *testing.T) {
	x, _ := readSetup(t, "auto")
	x.Run = &cappedRun{}
	r := x.Handle(context.Background(), sign(t, readExe("a", "disk.usage", map[string]string{})))
	if r.Status != Done || r.Output != "tail" || r.OutputSHA != strings.Repeat("b", 64) {
		t.Fatalf("%+v", r)
	}
}

func TestExecRunnerKeepsTheTailAndHashesAll(t *testing.T) {
	const n = 3_000_000
	exit, tail, sha, timedOut, err := ExecRunner{}.RunCapped(context.Background(), []string{"/bin/sh", "-c", "head -c 3000000 /dev/zero"}, 20*time.Second)
	if err != nil || timedOut || exit != 0 {
		t.Fatal(exit, timedOut, err)
	}
	want := sha256.Sum256(bytes.Repeat([]byte{0}, n))
	if sha != hex.EncodeToString(want[:]) || len(tail) != OutputMax {
		t.Fatalf("sha %s, tail %d bytes", sha, len(tail))
	}
}

// A descendant that left the process group and holds stdout used to hang the executor until it exited.
func TestExecRunnerDoesNotWaitForADescendantHoldingThePipe(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid")
	}
	start := time.Now()
	exit, tail, _, timedOut, err := ExecRunner{}.RunCapped(context.Background(), []string{"/bin/sh", "-c", "setsid sleep 8 & echo hi"}, 20*time.Second)
	if err != nil || timedOut || exit != 0 || !strings.Contains(string(tail), "hi") {
		t.Fatalf("exit %d timedOut %v err %v out %q", exit, timedOut, err, tail)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("waited %s for the descendant", d)
	}
}
