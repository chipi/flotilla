package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/chipi/flotilla/internal/hostcheck"
)

func TestHostCheckPassesOnlyWhenEveryLayerPasses(t *testing.T) {
	pass := hostcheck.Result{Host: "web1", Verdict: hostcheck.Pass, Layers: []hostcheck.Layer{{Name: "observe", Verdict: hostcheck.Pass,
		Evidence: []hostcheck.Line{{Verdict: hostcheck.Pass, Text: "the newest sample is 3s old"}}}}}
	unknown := hostcheck.Result{Host: "web2", Verdict: hostcheck.Unknown}
	var b bytes.Buffer
	if code := printHostChecks(&b, []hostcheck.Result{pass}); code != 0 || !strings.Contains(b.String(), "HOST CHECK PASS: 1 hosts") ||
		!strings.Contains(b.String(), "the newest sample is 3s old") {
		t.Fatalf("%d %s", code, b.String())
	}
	b.Reset()
	if code := printHostChecks(&b, []hostcheck.Result{pass, unknown}); code != 1 || !strings.Contains(b.String(), "HOST CHECK FAIL: web2 unknown (of 2 hosts)") {
		t.Fatalf("an unknown is not a pass: %d %s", code, b.String())
	}
	b.Reset()
	if code := printHostChecks(&b, nil); code != 1 || !strings.Contains(b.String(), "HOST CHECK FAIL: no enrolled host") {
		t.Fatalf("no host: %d %s", code, b.String())
	}
}

func TestProbePassesOnlyWhenTheHostRanIt(t *testing.T) {
	var b bytes.Buffer
	if code := printProbe(&b, "web1", "disk.usage", "probe-1", "done", "", "Filesystem Size\n", 0); code != 0 ||
		b.String() != "Filesystem Size\nPROBE PASS: disk.usage on web1 (execution probe-1)\n" {
		t.Fatalf("%d %q", code, b.String())
	}
	b.Reset()
	if code := printProbe(&b, "web1", "disk.usage", "probe-2", "refused", "read_ceiling off", "", 0); code != 1 ||
		!strings.Contains(b.String(), "PROBE FAIL: disk.usage on web1 (execution probe-2): refused") || !strings.Contains(b.String(), "read_ceiling off") {
		t.Fatalf("%d %q", code, b.String())
	}
}
