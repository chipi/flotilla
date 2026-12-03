package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostcheck"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §10: each host's three layers, computed on demand from what flotillad holds and one metrics query per
// host. A read: no ledger row, no plan.

func (s *Server) hostCheckRoutes(m *http.ServeMux) {
	m.Handle("GET /v1/hosts/check", s.auth(ActRead, s.hostChecks))
	m.Handle("GET /v1/hosts/{name}/check", s.auth(ActRead, s.hostCheck))
	m.Handle("POST /v1/hosts/{name}/probe", s.auth(ActHosts, s.hostProbe))
}

// HostChecks checks every enrolled, unrevoked host, or only name when it is not "".
func (s *Server) HostChecks(ctx context.Context, c Caller, name string) ([]hostcheck.Result, error) {
	if err := s.Check(ctx, c, ActRead); err != nil {
		return nil, err
	}
	return s.HostCheckResults(ctx, name)
}

// HostCheckResults is HostChecks for a caller already checked (the UI's session). A remote worker's link is not a
// host agent: it has no allowlist, no reads and no metrics of its own, so it is not checked.
func (s *Server) HostCheckResults(ctx context.Context, name string) ([]hostcheck.Result, error) {
	hs, err := s.Store.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	reads := map[string][]string{}
	if s.Sched != nil {
		for _, r := range s.Sched.Routines() {
			if d := DeclaredHostReads(r); r.Enabled && len(d) > 0 {
				reads[r.ID()] = d
			}
		}
	}
	writes := map[string]bool{}
	if s.Registry != nil {
		for _, a := range s.Registry.Actions() {
			writes[a] = true
		}
	}
	out := []hostcheck.Result{}
	for _, h := range hs {
		if hostca.WorkerIdentityRe.MatchString(h.Name) || name != "" && h.Name != name || name == "" && (h.RevokedAt != nil || h.EnrolledAt == nil) {
			continue
		}
		xs, err := s.Store.HostExecutions(ctx, h.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, hostcheck.Check(hostcheck.Inputs{Host: h, Executions: xs, Reads: reads, Writes: writes,
			Observe: s.observeHost(ctx, h), Now: time.Now().UTC(), ReadWithin: s.HostReadWithin,
			Intermittent: s.HostsIntermittent[h.Name], OfflineMax: s.HostOfflineMax}))
	}
	if name != "" && len(out) == 0 {
		return nil, problem(404, "no such host")
	}
	return out, nil
}

// observeHost is the age of the host's newest sample of hostcheck.Metric.
func (s *Server) observeHost(ctx context.Context, h store.Host) hostcheck.Observation {
	o := hostcheck.Observation{URL: s.MetricsURL != "", Instance: s.HostMetrics[h.Name]}
	if !o.URL || o.Instance == "" {
		return o
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q := url.Values{"query": {fmt.Sprintf(`max(timestamp(%s{instance=%q}))`, hostcheck.Metric, o.Instance)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.MetricsURL, "/")+"/api/v1/query", strings.NewReader(q.Encode()))
	if err != nil {
		o.Err = err.Error()
		return o
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		o.Err = "VictoriaMetrics did not answer"
		return o
	}
	defer resp.Body.Close()
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Value []any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		o.Err = "VictoriaMetrics answered " + resp.Status
		return o
	}
	if body.Status != "success" {
		o.Err = "VictoriaMetrics: " + body.Error
		return o
	}
	if len(body.Data.Result) == 0 || len(body.Data.Result[0].Value) != 2 {
		return o
	}
	v, _ := body.Data.Result[0].Value[1].(string)
	sec, err := strconv.ParseFloat(v, 64)
	if err != nil {
		o.Err = "VictoriaMetrics: a sample time " + v
		return o
	}
	o.Found = true
	o.Age = time.Since(time.Unix(0, int64(sec*float64(time.Second))))
	if o.Age < 0 {
		o.Age = 0
	}
	return o
}

func (s *Server) hostChecks(w http.ResponseWriter, r *http.Request, c Caller) {
	rs, err := s.HostChecks(r.Context(), c, "")
	if err != nil {
		writeAction(w, err, 0, nil)
		return
	}
	writeJSON(w, 200, map[string]any{"hosts": rs})
}

func (s *Server) hostCheck(w http.ResponseWriter, r *http.Request, c Caller) {
	rs, err := s.HostChecks(r.Context(), c, r.PathValue("name"))
	if err != nil {
		writeAction(w, err, 0, nil)
		return
	}
	writeJSON(w, 200, rs[0])
}
