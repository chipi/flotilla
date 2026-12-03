package hostcheck

import (
	"strings"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/store"
)

var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) string { return now.Add(-d).Format(store.TimeFormat) }

func enrolled() *string { s := at(48 * time.Hour); return &s }

// healthy is a host that passes every layer.
func healthy() Inputs {
	return Inputs{
		Host: store.Host{Name: "web1", EnrolledAt: enrolled(), Connected: true, LastContact: at(time.Second),
			CertNotAfter: now.Add(60 * 24 * time.Hour).Format(time.RFC3339), ReadCeiling: "auto",
			Allowlist: `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s","class":"read"},` +
				`{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s","class":"write"}]`},
		Executions: []store.HostExecution{
			{ID: "c1-x", Action: "disk.cleanup_known", Approved: "propose", Status: "done", SentAt: at(72 * time.Hour)},
			{ID: "c2-r1", Action: "disk.usage", Approved: "read", Status: "done", SentAt: at(time.Hour)},
		},
		Reads:   map[string][]string{"ops/disk-investigate": {"disk.usage"}},
		Observe: Observation{URL: true, Instance: "web1:9100", Found: true, Age: 20 * time.Second},
		Now:     now,
	}
}

func layer(t *testing.T, r Result, name string) Layer {
	t.Helper()
	for _, l := range r.Layers {
		if l.Name == name {
			return l
		}
	}
	t.Fatalf("no layer %s in %+v", name, r)
	return Layer{}
}

func has(l Layer, v Verdict, sub string) bool {
	for _, e := range l.Evidence {
		if e.Verdict == v && strings.Contains(e.Text, sub) {
			return true
		}
	}
	return false
}

func TestAHealthyHostPassesEveryLayer(t *testing.T) {
	r := Check(healthy())
	for _, n := range []string{Observe, Diagnose, Act} {
		if l := layer(t, r, n); l.Verdict != Pass {
			t.Errorf("%s: %s, want pass: %+v", n, l.Verdict, l.Evidence)
		}
	}
	if r.Verdict != Pass {
		t.Errorf("overall %s", r.Verdict)
	}
}

func TestObserve(t *testing.T) {
	cases := []struct {
		name string
		o    Observation
		want Verdict
		sub  string
	}{
		{"no instance", Observation{URL: true}, Unknown, "host_metrics"},
		{"no metrics url", Observation{Instance: "web1:9100"}, Unknown, "vm_url"},
		{"query failed", Observation{URL: true, Instance: "web1:9100", Err: "VictoriaMetrics did not answer"}, Unknown, "did not answer"},
		{"no sample", Observation{URL: true, Instance: "web1:9100"}, Fail, "no node_filesystem_avail_bytes"},
		{"stale", Observation{URL: true, Instance: "web1:9100", Found: true, Age: 6 * time.Minute}, Fail, "6m0s old"},
	}
	for _, c := range cases {
		in := healthy()
		in.Observe = c.o
		l := layer(t, Check(in), Observe)
		if l.Verdict != c.want || !has(l, c.want, c.sub) {
			t.Errorf("%s: %s %+v, want %s with %q", c.name, l.Verdict, l.Evidence, c.want, c.sub)
		}
	}
}

func TestDiagnose(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Inputs)
		want Verdict
		sub  string
	}{
		{"disconnected", func(in *Inputs) { in.Host.Connected = false }, Fail, "not connected"},
		{"revoked", func(in *Inputs) { s := at(time.Hour); in.Host.RevokedAt = &s }, Fail, "revoked"},
		{"certificate near its end", func(in *Inputs) {
			in.Host.CertNotAfter = now.Add(6 * 24 * time.Hour).Format(time.RFC3339)
		}, Fail, "certificate"},
		{"read_ceiling off", func(in *Inputs) { in.Host.ReadCeiling = "off" }, Fail, "read_ceiling is off"},
		{"read_ceiling not reported, no read to show it", func(in *Inputs) { in.Host.ReadCeiling = ""; in.Executions = in.Executions[:1] }, Unknown, "read_ceiling"},
		{"a declared read is a write here", func(in *Inputs) { in.Reads["ops/x"] = []string{"disk.cleanup_known"} }, Fail,
			"disk.cleanup_known is a write"},
		{"classes not reported", func(in *Inputs) {
			in.Host.Allowlist = `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s"}]`
		}, Pass, "ran"},
		{"no read yet", func(in *Inputs) { in.Executions = in.Executions[:1] }, Unknown, "no read"},
		{"last read too old", func(in *Inputs) { in.Executions[1].SentAt = at(25 * time.Hour) }, Unknown, "over 24h"},
		{"last read failed", func(in *Inputs) {
			in.Executions[1].Status, in.Executions[1].Detail = "refused", "read_ceiling off"
		}, Fail, "refused"},
	}
	for _, c := range cases {
		in := healthy()
		c.edit(&in)
		l := layer(t, Check(in), Diagnose)
		if l.Verdict != c.want || !has(l, c.want, c.sub) {
			t.Errorf("%s: %s %+v, want %s with %q", c.name, l.Verdict, l.Evidence, c.want, c.sub)
		}
	}
}

func TestADeclaredReadTheHostDoesNotListIsNotJudged(t *testing.T) {
	in := healthy()
	in.Reads["ops/x"] = []string{"gpu.status"}
	l := layer(t, Check(in), Diagnose)
	if l.Verdict != Pass || !has(l, Info, "gpu.status") {
		t.Errorf("%s %+v", l.Verdict, l.Evidence)
	}
}

func TestAReadInFlightIsNotTheLastRead(t *testing.T) {
	in := healthy()
	in.Executions = append(in.Executions, store.HostExecution{ID: "c3-r", Action: "disk.usage", Approved: "read", Status: store.ExecSent, SentAt: at(0)})
	if l := layer(t, Check(in), Diagnose); l.Verdict != Pass {
		t.Errorf("%s %+v", l.Verdict, l.Evidence)
	}
}

func TestAct(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Inputs)
		want Verdict
		sub  string
	}{
		{"never run is listed", func(in *Inputs) { in.Executions = in.Executions[1:] }, Pass, "never run"},
		{"last run failed", func(in *Inputs) { in.Executions[0].Status = "failed" }, Fail, "failed"},
		{"last run unknown", func(in *Inputs) { in.Executions[0].Status = "unknown" }, Fail, "unknown"},
		{"precondition false is not a failure", func(in *Inputs) { in.Executions[0].Status = "precondition_false" }, Pass, "precondition_false"},
		{"an older failure is not the last", func(in *Inputs) {
			in.Executions = append([]store.HostExecution{{ID: "c0", Action: "disk.cleanup_known", Approved: "propose", Status: "failed",
				SentAt: at(96 * time.Hour)}}, in.Executions...)
		}, Pass, "done"},
		{"classes not reported", func(in *Inputs) {
			in.Host.Allowlist = `[{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s"}]`
		}, Pass, "does not report"},
		{"a registry write with no class reported", func(in *Inputs) {
			in.Host.Allowlist = `[{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s"}]`
			in.Writes = map[string]bool{"disk.cleanup_known": true}
		}, Pass, "last ran"},
		{"no write actions", func(in *Inputs) {
			in.Host.Allowlist = `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s","class":"read"}]`
		}, Pass, "no write action"},
	}
	for _, c := range cases {
		in := healthy()
		c.edit(&in)
		l := layer(t, Check(in), Act)
		if l.Verdict != c.want || !has(l, c.want, c.sub) && !has(l, Info, c.sub) {
			t.Errorf("%s: %s %+v, want %s with %q", c.name, l.Verdict, l.Evidence, c.want, c.sub)
		}
	}
}

func TestTheOverallVerdictIsTheWorstLayer(t *testing.T) {
	in := healthy()
	in.Host.ReadCeiling, in.Executions = "", in.Executions[:1] // nothing shows reads run
	if r := Check(in); r.Verdict != Unknown {
		t.Errorf("one unknown: %s", r.Verdict)
	}
	in.Observe = Observation{URL: true, Instance: "web1:9100"}
	if r := Check(in); r.Verdict != Fail {
		t.Errorf("a fail and an unknown: %s", r.Verdict)
	}
}

// An agent older than RFC-0018 §10 reports no class and no read_ceiling. flotillad judges from what it holds: a read that ran
// proves the host runs reads, and its own registry names the writes. The agent needs no upgrade for its host to pass.
func TestAnOlderAgentIsJudgedFromWhatFlotilladHolds(t *testing.T) {
	in := healthy()
	in.Host.ReadCeiling = ""
	in.Host.Allowlist = `[{"name":"disk.usage","argv":["/bin/df"],"per_hour":30,"timeout":"10s"},` +
		`{"name":"disk.cleanup_known","argv":["/bin/rm"],"per_hour":2,"timeout":"1m0s"},` +
		`{"name":"gpu.status","argv":["/bin/nvidia-smi"],"per_hour":30,"timeout":"10s"}]`
	in.Writes = map[string]bool{"disk.cleanup_known": true}
	r := Check(in)
	d, a := layer(t, r, Diagnose), layer(t, r, Act)
	if d.Verdict != Pass || !has(d, Pass, "the last read ran, so this host runs reads") {
		t.Errorf("diagnose: %s %+v", d.Verdict, d.Evidence)
	}
	if a.Verdict != Pass || !has(a, Pass, "disk.cleanup_known: last ran") || !has(a, Info, "gpu.status: the agent does not report its class") {
		t.Errorf("act: %s %+v", a.Verdict, a.Evidence)
	}
	if r.Verdict != Pass {
		t.Errorf("overall %s", r.Verdict)
	}
	// with no read in the last day, nothing shows that reads run: unknown, never a pass
	in.Executions = in.Executions[:1]
	if d := layer(t, Check(in), Diagnose); d.Verdict != Unknown {
		t.Errorf("no read: %s %+v", d.Verdict, d.Evidence)
	}
}

// asleep is an intermittent host whose agent dropped `ago` ago, with its last sample and read from just before.
func asleep(ago time.Duration) Inputs {
	in := healthy()
	in.Intermittent = true
	in.Host.Connected = false
	in.Host.LastContact = at(ago)
	in.Observe.Age = ago + time.Minute
	in.Executions[1].SentAt = at(ago + time.Hour)
	return in
}

func TestAnIntermittentHostThatIsAsleepIsJudgedAsOfItsLastContact(t *testing.T) {
	in := asleep(30 * time.Hour)
	r := Check(in)
	if r.Verdict != Pass {
		t.Fatalf("overall %s: %+v", r.Verdict, r.Layers)
	}
	d := layer(t, r, Diagnose)
	if !has(d, Pass, "offline (intermittent) since "+in.Host.LastContact) {
		t.Errorf("connected line: %+v", d.Evidence)
	}
	if o := layer(t, r, Observe); !has(o, Pass, "1m0s old") {
		t.Errorf("observe is measured from the last contact: %+v", o.Evidence)
	}
}

func TestAnIntermittentHostThatIsNotAsleepIsJudgedLikeAnyOther(t *testing.T) {
	in := healthy()
	in.Intermittent = true
	in.Executions[1].SentAt = at(25 * time.Hour)
	if d := layer(t, Check(in), Diagnose); d.Verdict != Unknown {
		t.Errorf("a connected intermittent host with a 25h-old read: %s, want unknown", d.Verdict)
	}
	in = asleep(time.Hour)
	in.Host.Connected = true
	in.Observe.Age = 6 * time.Minute
	if o := layer(t, Check(in), Observe); o.Verdict != Fail {
		t.Errorf("a connected intermittent host with a stale sample: %s, want fail", o.Verdict)
	}
}

func TestAnIntermittentHostOfflineLongerThanTheMaxFails(t *testing.T) {
	in := asleep(8 * 24 * time.Hour)
	r := Check(in)
	if d := layer(t, r, Diagnose); d.Verdict != Fail || !has(d, Fail, "offline (intermittent) for over 7d") {
		t.Errorf("%s: %+v", d.Verdict, d.Evidence)
	}
	in = asleep(3 * 24 * time.Hour)
	in.OfflineMax = 48 * time.Hour
	if d := layer(t, Check(in), Diagnose); !has(d, Fail, "offline (intermittent) for over 2d") {
		t.Errorf("a configured max: %+v", d.Evidence)
	}
}

func TestAHostThatIsNotIntermittentFailsWhenNotConnected(t *testing.T) {
	in := asleep(time.Hour)
	in.Intermittent = false
	if d := layer(t, Check(in), Diagnose); !has(d, Fail, "not connected") {
		t.Errorf("%+v", d.Evidence)
	}
}

func TestTheReadWindowIsConfigurable(t *testing.T) {
	in := healthy()
	in.Executions[1].SentAt = at(2 * time.Hour)
	in.ReadWithin = time.Hour
	if d := layer(t, Check(in), Diagnose); d.Verdict != Unknown || !has(d, Unknown, "over 1h old") {
		t.Errorf("a 1h window and a 2h-old read: %s %+v", d.Verdict, d.Evidence)
	}
	in.ReadWithin = 72 * time.Hour
	in.Executions[1].SentAt = at(48 * time.Hour)
	if d := layer(t, Check(in), Diagnose); d.Verdict != Pass {
		t.Errorf("a 72h window and a 48h-old read: %s %+v", d.Verdict, d.Evidence)
	}
}
