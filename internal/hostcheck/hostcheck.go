// Package hostcheck is RFC-0018 §10: one verdict per layer of a host (observe, diagnose, act), from what flotillad
// already holds. It is a read: it changes nothing, and Check itself queries nothing.
package hostcheck

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/store"
)

type Verdict string

const (
	Pass    Verdict = "pass"
	Fail    Verdict = "fail"
	Unknown Verdict = "unknown"
	Info    Verdict = "info" // an evidence line that decides nothing
)

const (
	Observe  = "observe"
	Diagnose = "diagnose"
	Act      = "act"
)

const (
	// FreshFor is how old a host's newest sample may be: a few scrape intervals.
	FreshFor = 5 * time.Minute
	// CertMargin is the least a certificate may have left; the agent renews well before it.
	CertMargin = 7 * 24 * time.Hour
	// DefaultReadWithin is how recent the last read must be to count for diagnose (flotillad.yaml host_read_within).
	DefaultReadWithin = 24 * time.Hour
	// DefaultOfflineMax is how long an intermittent host may stay offline before that fails (host_offline_max).
	DefaultOfflineMax = 7 * 24 * time.Hour
	// Metric is the series observe looks for: the one the disk monitor reads.
	Metric = "node_filesystem_avail_bytes"
)

type Line struct {
	Verdict Verdict `json:"verdict"`
	Text    string  `json:"text"`
}

type Layer struct {
	Name     string  `json:"name"`
	Verdict  Verdict `json:"verdict"`
	Evidence []Line  `json:"evidence"`
}

type Result struct {
	Host    string    `json:"host"`
	At      time.Time `json:"at"`
	Verdict Verdict   `json:"verdict"`
	Layers  []Layer   `json:"layers"`
}

// Observation is the one metrics query's answer for a host.
type Observation struct {
	URL      bool   // flotillad has a metrics address (vm_url)
	Instance string // the host's instance (host_metrics); "" when none is named
	Err      string // the query failed
	Found    bool
	Age      time.Duration // of the newest sample, when found
}

type Inputs struct {
	Host       store.Host
	Executions []store.HostExecution // flotillad's record of the host's executions, oldest first
	Reads      map[string][]string   // each enabled routine's declared HOST_READS, by routine id
	Writes     map[string]bool       // flotillad's registry: the actions it plans as writes
	Observe    Observation
	Now        time.Time
	// ReadWithin is how recent the last read must be (flotillad.yaml host_read_within); 0 is DefaultReadWithin.
	ReadWithin time.Duration
	// Intermittent is a host whose machine sleeps (flotillad.yaml hosts_intermittent): while it is not connected it is judged as
	// of its last contact, until OfflineMax (host_offline_max; 0 is DefaultOfflineMax) has passed since.
	Intermittent bool
	OfflineMax   time.Duration
}

func Check(in Inputs) Result {
	r := Result{Host: in.Host.Name, At: in.Now, Layers: []Layer{observe(in), diagnose(in), act(in)}}
	r.Verdict = worst(r.Layers)
	return r
}

func worst(ls []Layer) Verdict {
	v := Pass
	for _, l := range ls {
		switch {
		case l.Verdict == Fail:
			return Fail
		case l.Verdict == Unknown:
			v = Unknown
		}
	}
	return v
}

// decided is a layer whose verdict is the worst of its lines (info lines decide nothing).
func decided(name string, lines []Line) Layer {
	v := Pass
	for _, l := range lines {
		if l.Verdict == Fail {
			v = Fail
			break
		}
		if l.Verdict == Unknown {
			v = Unknown
		}
	}
	return Layer{Name: name, Verdict: v, Evidence: lines}
}

func observe(in Inputs) Layer {
	o := in.Observe
	var l Line
	switch {
	case o.Instance == "":
		l = Line{Unknown, "no metrics instance is named for this host (flotillad.yaml host_metrics)"}
	case !o.URL:
		l = Line{Unknown, "flotillad has no metrics address (vm_url)"}
	case o.Err != "":
		l = Line{Unknown, "the metrics query for " + o.Instance + " failed: " + o.Err}
	case !o.Found:
		l = Line{Fail, fmt.Sprintf("no %s sample for instance %s", Metric, o.Instance)}
	default:
		age, as := o.Age, ""
		if since, off := offlineSince(in); off {
			// the sample's age was taken now; an asleep host's is what it was when it last spoke
			if age -= in.Now.Sub(since); age < 0 {
				age = 0
			}
			as = " (as of its last contact)"
		}
		if age > FreshFor {
			l = Line{Fail, fmt.Sprintf("the newest %s sample of %s is %s old%s (over %s)", Metric, o.Instance, age.Round(time.Second), as, FreshFor)}
		} else {
			l = Line{Pass, fmt.Sprintf("the newest %s sample of %s is %s old%s", Metric, o.Instance, age.Round(time.Second), as)}
		}
	}
	return decided(Observe, []Line{l})
}

// allowed is the allowlist the agent reported, by name; ok is false when it reported none or it does not parse.
func allowed(h store.Host) (map[string]hostwire.AllowedAction, bool) {
	var as []hostwire.AllowedAction
	if h.Allowlist == "" || json.Unmarshal([]byte(h.Allowlist), &as) != nil {
		return nil, false
	}
	m := make(map[string]hostwire.AllowedAction, len(as))
	for _, a := range as {
		m[a.Name] = a
	}
	return m, true
}

func parseTime(s string) (time.Time, bool) {
	for _, f := range []string{store.TimeFormat, time.RFC3339Nano} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func diagnose(in Inputs) Layer {
	h := in.Host
	var ls []Line
	switch {
	case h.RevokedAt != nil:
		ls = append(ls, Line{Fail, "revoked at " + *h.RevokedAt})
	case h.EnrolledAt == nil:
		ls = append(ls, Line{Fail, "not enrolled"})
	case !h.Connected:
		if since, off := offlineSince(in); !off {
			ls = append(ls, Line{Fail, "the agent is not connected (last contact " + h.LastContact + ")"})
		} else if in.Now.Sub(since) > in.offlineMax() {
			ls = append(ls, Line{Fail, "offline (intermittent) for over " + span(in.offlineMax())})
		} else {
			ls = append(ls, Line{Pass, "offline (intermittent) since " + h.LastContact})
		}
	default:
		ls = append(ls, Line{Pass, "connected, version " + h.Version + ", last contact " + h.LastContact})
	}
	if t, ok := parseTime(h.CertNotAfter); !ok {
		ls = append(ls, Line{Unknown, "the certificate's end is not known (" + h.CertNotAfter + ")"})
	} else if left := t.Sub(in.Now); left < CertMargin {
		ls = append(ls, Line{Fail, fmt.Sprintf("the certificate ends %s, in less than %s", t.UTC().Format(time.RFC3339), CertMargin)})
	} else {
		ls = append(ls, Line{Pass, "the certificate ends " + t.UTC().Format(time.RFC3339)})
	}
	last := lastRead(in)
	switch {
	case h.ReadCeiling == "auto":
		ls = append(ls, Line{Pass, "read_ceiling is auto"})
	case h.ReadCeiling == "off":
		ls = append(ls, Line{Fail, "read_ceiling is off: the host runs no read"})
	case last.Verdict == Pass:
		// an agent older than RFC-0018 §10 does not report it; a read it ran shows it the way the report would
		ls = append(ls, Line{Pass, "the agent does not report its read_ceiling; the last read ran, so this host runs reads"})
	default:
		ls = append(ls, Line{Unknown, "the agent does not report its read_ceiling, and no read ran within " + span(in.readWithin()) + " to show it"})
	}
	ls = append(ls, declaredReads(in)...)
	ls = append(ls, last)
	return decided(Diagnose, ls)
}

func declaredReads(in Inputs) []Line {
	as, ok := allowed(in.Host)
	routines := make([]string, 0, len(in.Reads))
	for r := range in.Reads {
		routines = append(routines, r)
	}
	sort.Strings(routines)
	var ls []Line
	for _, r := range routines {
		for _, n := range in.Reads[r] {
			a, listed := as[n]
			switch {
			case !ok:
				ls = append(ls, Line{Unknown, fmt.Sprintf("%s declares %s: the agent reported no allowlist", r, n)})
			case !listed:
				ls = append(ls, Line{Info, fmt.Sprintf("%s declares %s: not on this host", r, n)})
			case a.Class == "":
				ls = append(ls, Line{Info, fmt.Sprintf("%s declares %s: the agent does not report its class; the last read shows whether the host runs it", r, n)})
			case a.Class == "read":
				ls = append(ls, Line{Pass, fmt.Sprintf("%s declares %s: a read here", r, n)})
			default:
				ls = append(ls, Line{Fail, fmt.Sprintf("%s declares %s: %s is a %s action here, never run as a read", r, n, n, a.Class)})
			}
		}
	}
	return ls
}

// ended is an execution with a result: one in flight or never sent says nothing about the host yet.
func ended(x store.HostExecution) bool {
	return x.Status != store.ExecSent && x.Status != store.ExecNotSent
}

func lastRead(in Inputs) Line {
	for i := len(in.Executions) - 1; i >= 0; i-- {
		x := in.Executions[i]
		if x.Approved != "read" || !ended(x) {
			continue
		}
		ref := in.Now
		if since, off := offlineSince(in); off {
			ref = since
		}
		t, ok := parseTime(x.SentAt)
		if !ok || ref.Sub(t) > in.readWithin() {
			return Line{Unknown, fmt.Sprintf("the last read (%s %s, %s) is over %s old", x.Action, x.ID, x.SentAt, span(in.readWithin()))}
		}
		if x.Status != hostexec.Done {
			return Line{Fail, fmt.Sprintf("the last read (%s %s, %s) ended %s: %s", x.Action, x.ID, x.SentAt, x.Status, x.Detail)}
		}
		return Line{Pass, fmt.Sprintf("the last read (%s %s, %s) ran", x.Action, x.ID, x.SentAt)}
	}
	return Line{Unknown, "no read has run on this host (a probe read proves one)"}
}

func act(in Inputs) Layer {
	as, ok := allowed(in.Host)
	if !ok {
		return decided(Act, []Line{{Unknown, "the agent reported no allowlist"}})
	}
	names := make([]string, 0, len(as))
	for n := range as {
		names = append(names, n)
	}
	sort.Strings(names)
	var ls []Line
	writes := 0
	for _, n := range names {
		switch c := as[n].Class; {
		case c == "read":
			continue
		case c == "" && !in.Writes[n]:
			// an older agent: a write flotillad plans is in its registry; anything else it never sends as a write
			ls = append(ls, Line{Info, n + ": the agent does not report its class, and flotillad's registry plans no write by that name"})
			continue
		}
		writes++
		ls = append(ls, lastWrite(in, n))
	}
	if writes == 0 && len(ls) == 0 {
		ls = append(ls, Line{Info, "no write action on this host's allowlist"})
	}
	return decided(Act, ls)
}

func lastWrite(in Inputs, action string) Line {
	for i := len(in.Executions) - 1; i >= 0; i-- {
		x := in.Executions[i]
		if x.Action != action || x.Approved == "read" || !ended(x) {
			continue
		}
		switch x.Status {
		case hostexec.Done, hostexec.PreconditionFalse:
			return Line{Pass, fmt.Sprintf("%s: last ran %s (%s), %s", action, x.SentAt, x.ID, x.Status)}
		default:
			return Line{Fail, fmt.Sprintf("%s: last ran %s (%s), %s: %s", action, x.SentAt, x.ID, x.Status, x.Detail)}
		}
	}
	return Line{Info, action + ": never run"}
}
