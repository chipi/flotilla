package ui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/api"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §10: the Hosts page shows each host's three layers as badges linking to the host's Layers tab, which shows the evidence.
func TestHostsShowTheLayerCheck(t *testing.T) {
	f := setup(t)
	enrol(t, f, "backup-01")
	if err := f.st.RecordHostContact(context.Background(), store.HostContact{Host: "backup-01", Connected: true, Version: "v", LastContact: time.Now(),
		ReadCeiling: "off", Allowlist: `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s","class":"read"}]`}); err != nil {
		t.Fatal(err)
	}
	ck := f.signin(f.vic)
	_, page := f.do("GET", "/hosts", ck, nil, nil)
	page = html.UnescapeString(page)
	for _, s := range []string{"Layers", `href="/hosts/backup-01?tab=check#observe">observe unknown</a>`, `chip chip--stop chip--small" href="/hosts/backup-01?tab=check#diagnose">diagnose fail`, "act pass"} {
		if !strings.Contains(page, s) {
			t.Errorf("the Hosts page lacks %q", s)
		}
	}
	_, page = f.do("GET", "/hosts/backup-01?tab=check", ck, nil, nil)
	page = html.UnescapeString(page)
	for _, s := range []string{`id="diagnose"`, "read_ceiling is off: the host runs no read", "no metrics instance is named for this host", "An unknown is not a pass"} {
		if !strings.Contains(page, s) {
			t.Errorf("the Layers tab lacks %q", s)
		}
	}
}

type probeLink struct{ n int }

func (p *probeLink) Execute(context.Context, string, string, []byte, time.Duration) (hostexec.Result, error) {
	p.n++
	return hostexec.Result{Status: hostexec.Done, Output: "Filesystem Size Used", OutputSHA: strings.Repeat("c", 64)}, nil
}

// An operator probes a read from the Layers tab; the output is in the POST's answer only, and a viewer has no button.
func TestHostProbeFromTheLayersTab(t *testing.T) {
	f := setup(t)
	enrol(t, f, "backup-01")
	if err := f.st.RecordHostContact(context.Background(), store.HostContact{Host: "backup-01", Connected: true, Version: "v", LastContact: time.Now(),
		ReadCeiling: "auto", Allowlist: `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s","class":"read"}]`}); err != nil {
		t.Fatal(err)
	}
	link := &probeLink{}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	f.ui.API.Exec = &api.Executions{Link: link, Key: key, KeyID: "k1"}
	if _, page := f.do("GET", "/hosts/backup-01?tab=check", f.signin(f.vic), nil, nil); strings.Contains(page, `action="/hosts/backup-01/probe"`) {
		t.Error("a viewer has a probe button")
	}
	ck, csrf := f.csrfOf(f.addOperator())
	if _, page := f.do("GET", "/hosts/backup-01?tab=check", ck, nil, nil); !strings.Contains(page, `action="/hosts/backup-01/probe"`) {
		t.Fatal("an operator has no probe button")
	}
	resp, page := f.do("POST", "/hosts/backup-01/probe", ck, url.Values{"csrf": {csrf}, "action": {"disk.usage"}}, nil)
	if resp.StatusCode != 200 || !strings.Contains(page, "Filesystem Size Used") || !strings.Contains(page, "Probe read") || link.n != 1 {
		t.Fatalf("%d sent %d: %s", resp.StatusCode, link.n, grep(page, "Probe"))
	}
	if strings.Contains(resp.Request.URL.String(), "Filesystem") {
		t.Fatal("the output is in a URL")
	}
	resp, _ = f.do("POST", "/hosts/backup-01/probe", ck, url.Values{"csrf": {csrf}, "action": {"gpu.status"}}, nil)
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") || link.n != 1 {
		t.Fatalf("an unlisted action: %q, sent %d", loc, link.n)
	}
}
