// Package api is flotillad's HTTP API, the one surface the CLI (and later the UI and MCP) use.
//
// Every request but /healthz carries a bearer token: a caller's from the callers file (agents, workers,
// and the operator token kept for bootstrap and break-glass), or a person's (users.go, ADR-0014). What a
// role may do is one table, authorize.go:
//   - agent: read, start a run, pause a routine, STOP a fleet (making things safer is never gated);
//   - viewer: read; operator: also resume, start a STOPped fleet, set autonomy; admin: also users.
//
// An agent can never do what only an operator may (AGENTS.md rule 2). Loosening needs a reason. Every
// change is recorded in the event log with the caller's name (a person's is user:<name>).
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/chipi/flotilla/internal/hook"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/policy"
	"github.com/chipi/flotilla/internal/registry"
	"github.com/chipi/flotilla/internal/runtoken"
	"github.com/chipi/flotilla/internal/sched"
	"github.com/chipi/flotilla/internal/spec"
	"github.com/chipi/flotilla/internal/store"
	"github.com/chipi/flotilla/internal/worker"
)

const (
	RoleAgent    = "agent"
	RoleOperator = "operator"
	// RoleWorker is a worker's routine reading and writing its fleet's ledger (RFC-0002 §9 step 5), and
	// nothing else. Its callers are not in the callers file: flotillad makes one per worker from the token
	// it already holds for that worker (WorkerCallers).
	RoleWorker = "worker"
	// RoleRun is one run's own token (internal/runtoken): what RoleWorker may do, as that run only. The namespace and run id of what it
	// writes are the run's own, whatever the request says.
	RoleRun = "run"
)

// WorkerCallers are the ledger's callers: one per worker, by the token flotillad shares with it, in name order (so a token two
// workers share always resolves to the same one).
func WorkerCallers(tokens map[string]string) []Caller {
	names := make([]string, 0, len(tokens))
	for name := range tokens {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Caller, 0, len(names))
	for _, name := range names {
		out = append(out, Caller{Name: "worker:" + name, Role: RoleWorker, TokenSHA256: HashToken(tokens[name])})
	}
	return out
}

// SharedWorkerTokens names the workers that hold one token between them, as "a and b" pairs. A shared token cannot say which
// of them is calling; the run tokens do.
func SharedWorkerTokens(tokens map[string]string) []string {
	byHash := map[string][]string{}
	for name, tok := range tokens {
		h := HashToken(tok)
		byHash[h] = append(byHash[h], name)
	}
	var out []string
	for _, names := range byHash {
		if len(names) > 1 {
			sort.Strings(names)
			out = append(out, strings.Join(names, " and "))
		}
	}
	sort.Strings(out)
	return out
}

type Caller struct {
	Name        string `yaml:"name"`
	Role        string `yaml:"role"`
	TokenSHA256 string `yaml:"token_sha256"`
	// User is a person from the store (ADR-0014), not a callers-file entry.
	User bool `yaml:"-"`
	// Run is the run a RoleRun caller's token was issued for (internal/runtoken); nil for every other caller.
	Run *runtoken.Run `yaml:"-"`
}

type Callers struct {
	Callers []Caller `yaml:"callers"`
}

// LoadCallers reads the callers file. Tokens are stored as SHA-256 hashes, never in clear.
func LoadCallers(path string) ([]Caller, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var c Callers
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	names := map[string]bool{}
	for _, x := range c.Callers {
		if x.Name == "" || names[x.Name] {
			return nil, fmt.Errorf("%s: caller names must be set and unique (%q)", path, x.Name)
		}
		names[x.Name] = true
		if x.Role != RoleAgent && x.Role != RoleOperator {
			return nil, fmt.Errorf("%s: caller %s: role %q, want agent or operator", path, x.Name, x.Role)
		}
		if b, err := hex.DecodeString(x.TokenSHA256); err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("%s: caller %s: token_sha256 must be 64 hex characters", path, x.Name)
		}
	}
	if len(c.Callers) == 0 {
		return nil, fmt.Errorf("%s: no callers", path)
	}
	return c.Callers, nil
}

// HashToken is what goes in the callers file for a token.
func HashToken(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}

type Server struct {
	Sched   *sched.Scheduler
	Store   *store.Store
	Workers map[string]*worker.Client
	// Remote is every configured remote worker's link (their runs go over the host endpoint, so Workers has none of them); nil: none
	Remote  func() []RemoteWorker
	Callers []Caller
	Version string
	Log     *slog.Logger
	// The registry policy reads (ADR-0011) and the guardrails' numbers (RFC-0004 §5.3); a nil registry
	// refuses every plan.
	Registry *registry.Registry
	Limits   policy.Limits
	// The host agents' intermediate CA and the root over it (ADR-0006 §3); nil: no host can enrol.
	HostCA   *hostca.CA
	HostRoot *x509.Certificate
	// Sending decided executions to hosts (ADR-0006 §4); nil: none are sent.
	Exec *Executions
	// Approvals in Slack through the connector (slack.go); nil: Slack is not wired.
	Slack *SlackConfig
	// SpecsDir is the fleets folder flotillad loaded its routines from. A version re-record reads the folder as it is
	// now (the running copy is the one whose hash no longer matches); empty: the routines as loaded.
	SpecsDir string
	// RunTokens resolves a run's own token (internal/runtoken); nil: no run tokens, as before.
	RunTokens *runtoken.Registry
	// RoutineActionMax is flotillad.yaml's routine_actions.max_autonomy: propose or auto; "" is propose (RoutineActionCeiling).
	RoutineActionMax string
	// Examples is the examples catalogue (flotillad.yaml examples_dir), or nil. Only the status and the UI read it; no routine is named by it.
	Examples *spec.Catalogue
	// Hooks are flotillad.yaml's hooks: by name (RFC-0014 §4.2); nil or empty: POST /hooks/{name} answers 404.
	Hooks map[string]*hook.Hook
	// VictoriaMetrics (vm_url) and each host's metrics instance (host_metrics), for the host check's observe layer (RFC-0018 §10).
	MetricsURL  string
	HostMetrics map[string]string
	// The host check's windows (flotillad.yaml host_read_within, host_offline_max; 0 is the default) and the hosts it judges as of their last
	// contact while offline (hosts_intermittent, RFC-0018 §10).
	HostReadWithin, HostOfflineMax time.Duration
	HostsIntermittent              map[string]bool
}

type ctxKey struct{}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.Version})
	})
	m.Handle("GET /v1/status", s.auth(ActRead, s.status))
	m.Handle("GET /v1/runs", s.auth(ActRead, s.runs))
	m.Handle("GET /v1/events", s.auth(ActRead, s.events))
	m.Handle("GET /v1/cases", s.auth(ActRead, s.cases))
	m.Handle("GET /v1/cases/{id}", s.auth(ActRead, s.caseShow))
	m.Handle("GET /v1/actions", s.auth(ActRead, s.actionsList))
	m.Handle("POST /v1/actions/{name}/autonomy", s.auth(ActAutonomy, s.actionAutonomy))
	m.Handle("GET /v1/holds", s.auth(ActRead, s.holds))
	m.Handle("POST /v1/holds", s.auth(ActHold, s.holdAdd))
	m.Handle("POST /v1/holds/{id}/lift", s.auth(ActUnhold, s.holdLift))
	m.Handle("POST /v1/routines/{fleet}/{routine}/run", s.auth(ActRun, s.run))
	m.Handle("POST /v1/runs/{id}/cancel", s.auth(ActCancel, s.runCancel))
	m.Handle("POST /v1/routines/{fleet}/{routine}/pause", s.auth(ActPause, s.pause))
	m.Handle("POST /v1/routines/{fleet}/{routine}/resume", s.auth(ActResume, s.resume))
	m.Handle("POST /v1/routines/{fleet}/{routine}/autonomy", s.auth(ActAutonomy, s.autonomy))
	m.Handle("POST /v1/fleets/{fleet}/stop", s.auth(ActStop, s.stopFleet))
	m.Handle("POST /v1/fleets/{fleet}/start", s.auth(ActStart, s.startFleet))
	m.Handle("POST /v1/freeze", s.auth(ActFreeze, s.freeze))
	m.Handle("POST /v1/unfreeze", s.auth(ActUnfreeze, s.unfreeze))
	s.versionRoutes(m)
	s.userRoutes(m)
	s.hostRoutes(m)
	s.caseRoutes(m)
	s.evalRoutes(m)
	s.ledgerRoutes(m)
	s.inputRoutes(m)
	s.pairRoutes(m)
	return m
}

// WorkerHandler serves the workers' listener (flotillad's worker_listen): the ledger, /healthz, the cases
// a review routine reads and the notes it proposes (ADR-0016), and nothing else, so the full API can stay
// on loopback while a worker's routine reaches what it needs.
func (s *Server) WorkerHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.Version})
	})
	s.ledgerRoutes(m)
	// what a worker's review routine reads and proposes (ADR-0016): cases, read only, and notes
	m.Handle("GET /v1/cases", s.auth(ActCaseRead, s.cases))
	m.Handle("GET /v1/cases/{id}", s.auth(ActCaseRead, s.caseShow))
	m.Handle("POST /v1/cases/{id}/notes", s.auth(ActNotePropose, s.caseNote))
	m.Handle("POST /v1/cases/{id}/host-read", s.auth(ActHostRead, s.hostRead))
	return m
}

// ledgerRoutes: a worker's or a run's ledger calls, and the operator's (ActLedgerSync) import and reads, which is how a fleet's ledger is
// loaded and checked (signal-fleet/mvp/ledger_sync.py) when run_tokens is required and a worker's own token opens nothing. The
// operator reads and imports; the rows a routine writes stay the routine's (ActLedger only).
func (s *Server) ledgerRoutes(m *http.ServeMux) {
	m.Handle("GET /v1/ledger/filings", s.authAny(s.ledgerFilings, ActLedger, ActLedgerSync))
	m.Handle("POST /v1/ledger/filings", s.auth(ActLedger, s.ledgerWriteFiling))
	m.Handle("GET /v1/ledger/entries", s.authAny(s.ledgerEntries, ActLedger, ActLedgerSync))
	m.Handle("POST /v1/ledger/entries", s.auth(ActLedger, s.ledgerAppendEntry))
	m.Handle("GET /v1/ledger/counts", s.authAny(s.ledgerCounts, ActLedger, ActLedgerSync))
	m.Handle("POST /v1/ledger/import", s.authAny(s.ledgerImport, ActLedger, ActLedgerSync))
}

// authAny is auth for a route more than one kind of caller may use: it passes a caller any of the actions allows, and refuses with the
// first action's message.
func (s *Server) authAny(h func(http.ResponseWriter, *http.Request, Caller), first Action, more ...Action) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			writeJSON(w, 401, map[string]string{"error": "a bearer token is required"})
			return
		}
		who, err := s.WhoIs(r.Context(), tok)
		if err != nil {
			writeErr(w, err)
			return
		}
		if who == nil {
			writeJSON(w, 401, map[string]string{"error": "unknown token"})
			return
		}
		role, err := s.EffectiveRole(r.Context(), *who)
		if err != nil {
			writeErr(w, err)
			return
		}
		allowed := Authorize(role, first)
		for _, a := range more {
			allowed = allowed || Authorize(role, a)
		}
		if !allowed { // refused: Check says why, and logs it
			writeAction(w, s.Check(r.Context(), *who, first), 0, nil)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, *who)), *who)
	})
}

// WhoIs resolves a bearer token: the callers file first (the first match, in the order of the list), then a run's own token,
// then the store's users. nil when unknown.
func (s *Server) WhoIs(ctx context.Context, tok string) (*Caller, error) {
	got := HashToken(tok)
	for i := range s.Callers {
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.Callers[i].TokenSHA256)) == 1 {
			c := s.Callers[i]
			return &c, nil
		}
	}
	if s.RunTokens != nil {
		if run, ok := s.RunTokens.Resolve(tok); ok {
			return &Caller{Name: "worker:" + run.Worker, Role: RoleRun, Run: &run}, nil
		}
	}
	u, err := s.Store.UserByToken(ctx, got)
	if err != nil || u == nil {
		return nil, err
	}
	return &Caller{Name: "user:" + u.Name, Role: u.Role, User: true}, nil
}

// EffectiveRole is the role the table is read with. The callers-file operator token is an operator only
// while no admin exists (so an installation works before its first user); after that it is retired:
// bootstrap and break-glass are the users endpoint's own check (users.go).
func (s *Server) EffectiveRole(ctx context.Context, c Caller) (string, error) {
	if c.User || c.Role != RoleOperator {
		return c.Role, nil
	}
	n, err := s.Store.ActiveAdmins(ctx)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return "retired-operator-token", nil
	}
	return RoleOperator, nil
}

func (s *Server) auth(a Action, h func(http.ResponseWriter, *http.Request, Caller)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			writeJSON(w, 401, map[string]string{"error": "a bearer token is required"})
			return
		}
		who, err := s.WhoIs(r.Context(), tok)
		if err != nil {
			writeErr(w, err)
			return
		}
		if who == nil {
			writeJSON(w, 401, map[string]string{"error": "unknown token"})
			return
		}
		// The users endpoints decide the callers-file operator's bootstrap themselves (users.go).
		if !(a == ActUsers && !who.User && who.Role == RoleOperator) {
			if err := s.Check(r.Context(), *who, a); err != nil {
				writeAction(w, err, 0, nil)
				return
			}
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, *who)), *who)
	})
}

// reason reads a loosening action's reason from the JSON body ({"reason": "..."}); "" when absent.
func reason(r *http.Request, w http.ResponseWriter) string {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	return strings.TrimSpace(body.Reason)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, _ Caller) {
	routines, workers, err := s.Status(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	fr, err := s.FreezeState(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	out := map[string]any{"version": s.Version, "freeze": fr, "routines": routines, "workers": workers}
	if s.Examples != nil {
		out["examples"] = s.Examples.Examples()
	}
	writeJSON(w, 200, out)
}

func (s *Server) runs(w http.ResponseWriter, r *http.Request, _ Caller) {
	limit := 20
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	runs, err := s.Store.Runs(r.Context(), r.URL.Query().Get("routine"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"runs": runs})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, _ Caller) {
	limit := 50
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 1000 {
		limit = v
	}
	ev, err := s.Store.Events(r.Context(), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"events": ev})
}

// cases lists cases, the most recently changed first: open ones unless all=1; status and kind narrow it.
func (s *Server) cases(w http.ResponseWriter, r *http.Request, _ Caller) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	cs, err := s.Store.Cases(r.Context(), store.CaseFilter{Open: q.Get("all") != "1", Status: q.Get("status"), Kind: q.Get("kind"), Limit: limit})
	if err != nil {
		writeErr(w, err)
		return
	}
	if cs == nil {
		cs = []store.Case{} // a list, never null, for every client
	}
	writeJSON(w, 200, map[string]any{"cases": cs})
}

// caseShow is one case and its whole timeline: "flotilla case show <id> is the whole story" (ADR-0005).
func (s *Server) caseShow(w http.ResponseWriter, r *http.Request, _ Caller) {
	c, err := s.Store.Case(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNoSuchCase) {
		writeJSON(w, 404, map[string]string{"error": "no such case"})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	ev, err := s.Store.CaseEvents(r.Context(), c.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	plans, err := s.Store.Plans(r.Context(), c.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"case": c, "events": ev, "plans": plans})
}

func routineID(r *http.Request) string { return r.PathValue("fleet") + "/" + r.PathValue("routine") }

// writeAction answers an action's result: a Problem's code and message, or ok with the body given.
// withNote adds the deprecated-word note to an action's answer when there is one.
func withNote(ok map[string]string, note string) map[string]string {
	if note != "" {
		ok["note"] = note
	}
	return ok
}

func writeAction(w http.ResponseWriter, err error, code int, ok map[string]string) {
	if p := AsProblem(err); p != nil {
		writeJSON(w, p.Code, map[string]string{"error": p.Msg})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, code, ok)
}

// run starts a run in the background and answers at once.
func (s *Server) run(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.RunNow(r.Context(), c, "api", routineID(r))
	writeAction(w, err, 202, map[string]string{"started": routineID(r), "by": c.Name})
}

// runCancel cancels one run in flight (an operator's; the body's reason is required).
func (s *Server) runCancel(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.CancelRun(r.Context(), c, "api", r.PathValue("id"), reason(r, w))
	writeAction(w, err, 200, map[string]string{"cancelled": r.PathValue("id"), "by": c.Name})
}

// pause pauses a routine: its next runs are skipped, and a run in flight finishes (only STOP cancels).
func (s *Server) pause(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetPaused(r.Context(), c, "api", routineID(r), true, "")
	writeAction(w, err, 200, map[string]string{"subject": routineID(r), sched.KeyPaused: "1", "by": c.Name})
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetPaused(r.Context(), c, "api", routineID(r), false, reason(r, w))
	writeAction(w, err, 200, map[string]string{"subject": routineID(r), sched.KeyPaused: "0", "by": c.Name})
}

func (s *Server) stopFleet(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetStopped(r.Context(), c, "api", r.PathValue("fleet"), true, "")
	writeAction(w, err, 200, map[string]string{"subject": r.PathValue("fleet"), sched.KeyStop: "1", "by": c.Name})
}

func (s *Server) startFleet(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetStopped(r.Context(), c, "api", r.PathValue("fleet"), false, reason(r, w))
	writeAction(w, err, 200, map[string]string{"subject": r.PathValue("fleet"), sched.KeyStop: "0", "by": c.Name})
}

func (s *Server) freeze(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetFrozen(r.Context(), c, "api", true, "")
	writeAction(w, err, 200, map[string]string{"subject": sched.FreezeSubject, sched.KeyFrozen: "1", "by": c.Name})
}

func (s *Server) unfreeze(w http.ResponseWriter, r *http.Request, c Caller) {
	err := s.SetFrozen(r.Context(), c, "api", false, reason(r, w))
	writeAction(w, err, 200, map[string]string{"subject": sched.FreezeSubject, sched.KeyFrozen: "0", "by": c.Name})
}

func (s *Server) autonomy(w http.ResponseWriter, r *http.Request, c Caller) {
	var body struct {
		Autonomy string `json:"autonomy"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "body: {\"autonomy\": \"record|propose|auto\", \"reason\": \"...\"}"})
		return
	}
	level, note := spec.CanonicalLevel(body.Autonomy)
	err := s.SetAutonomy(r.Context(), c, "api", routineID(r), level, body.Reason)
	writeAction(w, err, 200, withNote(map[string]string{"routine": routineID(r), "autonomy": level, "by": c.Name}, note))
}

func (s *Server) hasFleet(f string) bool {
	for _, j := range s.Sched.Routines() {
		if j.Fleet == f {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := 500
	if errors.Is(err, context.Canceled) {
		code = 499
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
