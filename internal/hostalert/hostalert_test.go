package hostalert

import (
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/store"
)

var now = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) string { return now.Add(d).Format(store.TimeFormat) }

func ptr(s string) *string { return &s }

func host(name string, mod func(*store.Host)) store.Host {
	h := store.Host{Name: name, EnrolledAt: ptr(at(-48 * time.Hour)), Connected: true, LastContact: at(-10 * time.Second),
		CertNotAfter: at(20 * 24 * time.Hour)}
	mod(&h)
	return h
}

func kinds(as []Alert) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Host+":"+a.Kind)
	}
	return strings.Join(out, " ")
}

func TestCheck(t *testing.T) {
	hosts := []store.Host{
		host("ok", func(h *store.Host) {}),
		host("gone", func(h *store.Host) { h.Connected = false; h.LastContact = at(-6 * time.Minute) }),
		host("blip", func(h *store.Host) { h.Connected = false; h.LastContact = at(-4 * time.Minute) }),
		host("never", func(h *store.Host) {
			h.Connected = false
			h.LastContact = ""
			h.EnrolledAt = ptr(at(-10 * time.Minute))
		}),
		host("ahead", func(h *store.Host) { h.ClockOffsetMS = 31000 }),
		host("behind", func(h *store.Host) { h.ClockOffsetMS = -31000 }),
		host("within", func(h *store.Host) { h.ClockOffsetMS = 30000 }),
		host("skew-but-down", func(h *store.Host) { h.Connected = false; h.LastContact = at(-time.Minute); h.ClockOffsetMS = 99000 }),
		host("expiring", func(h *store.Host) { h.CertNotAfter = at(6 * 24 * time.Hour) }),
		host("revoked", func(h *store.Host) {
			h.Connected = false
			h.RevokedAt = ptr(at(-time.Hour))
			h.LastContact = at(-time.Hour)
		}),
		host("unenrolled", func(h *store.Host) { h.EnrolledAt = nil; h.Connected = false }),
	}
	got := kinds(Check(hosts, now, Defaults))
	want := "gone:not_connected never:not_connected ahead:clock_skew behind:clock_skew expiring:certificate_expiring"
	if got != want {
		t.Fatalf("alerts:\n %s\nwant:\n %s", got, want)
	}
}

func TestWatcher(t *testing.T) {
	var w Watcher
	a, b := Alert{"host-01", NotConnected, "x"}, Alert{"host-01", ClockSkew, "y"}
	if s, c := w.Update([]Alert{a}); kinds(s) != "host-01:not_connected" || len(c) != 0 {
		t.Fatalf("first: %v %v", s, c)
	}
	if s, c := w.Update([]Alert{a, b}); kinds(s) != "host-01:clock_skew" || len(c) != 0 {
		t.Fatalf("still on is not started again: %v %v", s, c)
	}
	if s, c := w.Update([]Alert{b}); len(s) != 0 || kinds(c) != "host-01:not_connected" {
		t.Fatalf("cleared: %v %v", s, c)
	}
	if s, c := w.Update(nil); len(s) != 0 || kinds(c) != "host-01:clock_skew" {
		t.Fatalf("all cleared: %v %v", s, c)
	}
}

// An intermittent host (a laptop's remote worker link, which drops whenever the laptop sleeps) raises no
// not_connected, and still raises every other kind.
func TestIntermittentHostRaisesNoNotConnected(t *testing.T) {
	hosts := []store.Host{
		host("laptop", func(h *store.Host) { h.Connected = false; h.LastContact = at(-6 * time.Hour) }),
		host("laptop-skewed", func(h *store.Host) { h.ClockOffsetMS = 31000; h.CertNotAfter = at(time.Hour) }),
		host("server", func(h *store.Host) { h.Connected = false; h.LastContact = at(-6 * time.Hour) }),
	}
	l := Defaults
	l.Intermittent = map[string]bool{"laptop": true, "laptop-skewed": true}
	got := kinds(Check(hosts, now, l))
	want := "laptop-skewed:clock_skew laptop-skewed:certificate_expiring server:not_connected"
	if got != want {
		t.Fatalf("alerts:\n %s\nwant:\n %s", got, want)
	}
}

func behindLimits() Limits {
	l := Defaults
	l.Version, l.SignedBuilds, l.Started = "sha-2222222", true, now.Add(-time.Hour)
	return l
}

func TestVersionBehind(t *testing.T) {
	old := func(h *store.Host) { h.Version = "sha-1111111"; h.ConnectedAt = at(-20 * time.Minute) }
	cases := []struct {
		name string
		h    store.Host
		mod  func(*Limits)
		want string
	}{
		{"a host behind for over 15m", host("a", old), nil, "a:version_behind"},
		{"behind for 10m since it connected", host("b", func(h *store.Host) { old(h); h.ConnectedAt = at(-10 * time.Minute) }), nil, ""},
		{"behind for 10m since flotillad started", host("c", old), func(l *Limits) { l.Started = now.Add(-10 * time.Minute) }, ""},
		{"at flotillad's version", host("d", func(h *store.Host) { old(h); h.Version = "sha-2222222" }), nil, ""},
		{"no signed build to update to", host("e", old), func(l *Limits) { l.SignedBuilds = false }, ""},
		{"flotillad's version unknown", host("f", old), func(l *Limits) { l.Version = "" }, ""},
		{"not connected", host("g", func(h *store.Host) { old(h); h.Connected = false; h.LastContact = at(-time.Minute) }), nil, ""},
		{"a worker link", host("w-triage-node1", old), nil, ""},
	}
	for _, c := range cases {
		l := behindLimits()
		if c.mod != nil {
			c.mod(&l)
		}
		if got := kinds(Check([]store.Host{c.h}, now, l)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAnIntermittentHostThatIsOfflineIsNotJudgedForItsVersion(t *testing.T) {
	l := behindLimits()
	l.Intermittent = map[string]bool{"laptop": true}
	h := host("laptop", func(h *store.Host) {
		h.Version = "sha-1111111"
		h.Connected = false
		h.LastContact = at(-6 * time.Hour)
	})
	if got := kinds(Check([]store.Host{h}, now, l)); got != "" {
		t.Fatalf("alerts: %q", got)
	}
}
