package ui

import (
	"context"
	"html"
	"strings"
	"testing"
	"time"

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
