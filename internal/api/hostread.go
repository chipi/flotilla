package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/chipi/flotilla/internal/cases"
	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/policy"
	"github.com/chipi/flotilla/internal/spec"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §4: a routine investigating a case may run a read its case's own host lists, with no plan and no
// approval. flotillad signs it like any execution (Approved: read); the host decides whether to run it (its
// read_ceiling, its allowlist's class, its rate limit). Nothing here touches policy's autonomy ladder, and the
// route is on the worker listener only: no MCP tool, no operator or agent token.

// MaxReadsPerCase bounds the reads one case may run, whatever each host's own hourly limit says.
const MaxReadsPerCase = 20

// readWait is how long a read waits for its host's answer: past the longest read timeout hostcfg allows.
const readWait = 90 * time.Second

var (
	readActionRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	readParamRe  = regexp.MustCompile(`^[A-Za-z0-9._/@%+-]{1,200}$`)
)

// HostReadRequest is what a routine asks: a read action by name, its enum parameters, and optionally the host it
// believes the case is on (refused when it is not the case's own).
type HostReadRequest struct {
	Host   string            `json:"host,omitempty"`
	Action string            `json:"action"`
	Params map[string]string `json:"params,omitempty"`
}

// HostReadResult is what the host reported. Output is the host's capped output; flotillad keeps only its hash.
type HostReadResult struct {
	ExecutionID string `json:"execution_id"`
	Host        string `json:"host"`
	Status      string `json:"status"`
	ExitCode    int    `json:"exit_code"`
	Output      string `json:"output,omitempty"`
	OutputSHA   string `json:"output_sha256,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// bindRead is what ties a read to its case: the run is a live run of the routine that acts on the case's kind and stage
// (a run token holds its routine, not a case, so the case's own acting routine is the binding), the action is one that
// routine declares (HOST_READS in its command), and that routine may run now: its fleet not STOPped, it not paused, the
// installation not frozen and its autonomy above record.
func (s *Server) bindRead(ctx context.Context, c Caller, cs store.Case, action string) error {
	if s.Sched == nil {
		return problem(503, "no scheduler")
	}
	var j *spec.Routine
	for _, r := range s.Sched.Routines() {
		if r.Enabled && r.OnCase() == cs.Kind && r.OnStage() == cs.Stage && r.ID() == c.Run.Routine {
			j = r
			break
		}
	}
	if j == nil {
		return problem(403, "%s is not the routine that acts on case %s (%s, stage %q)", c.Run.Routine, cs.ID, cs.Kind, cs.Stage)
	}
	if j.Fleet != cs.Fleet {
		return problem(403, "%s is of fleet %s, case %s of fleet %s", j.ID(), j.Fleet, cs.ID, cs.Fleet)
	}
	if !slices.Contains(DeclaredHostReads(j), action) {
		return problem(403, "%s declares no host read %q", j.ID(), action)
	}
	if frozen, err := s.Sched.Frozen(ctx); err != nil {
		return err
	} else if frozen {
		return problem(409, "the installation is frozen")
	}
	if held, err := s.Sched.Held(ctx, j); err != nil {
		return err
	} else if held {
		return problem(409, "%s is held (its fleet STOPped or the routine paused)", j.ID())
	}
	if level, err := s.Sched.Autonomy(ctx, j); err != nil {
		return err
	} else if level == spec.AutonomyRecord {
		return problem(409, "%s runs at record: it reads no host", j.ID())
	}
	return nil
}

// DeclaredHostReads are the read actions a routine declares: HOST_READS=a,b in its run command, the assignment the
// sop-investigate block's flow writes (the same list the routine tells its model).
func DeclaredHostReads(j *spec.Routine) []string {
	for _, f := range strings.Fields(j.Run.Command) {
		if v, ok := strings.CutPrefix(f, "HOST_READS="); ok {
			var out []string
			for _, n := range strings.Split(v, ",") {
				if n = strings.TrimSpace(n); n != "" {
					out = append(out, n)
				}
			}
			return out
		}
	}
	return nil
}

func (s *Server) hostRead(w http.ResponseWriter, r *http.Request, c Caller) {
	var req HostReadRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "a JSON body {action, params}"})
		return
	}
	res, err := s.HostRead(r.Context(), c, r.PathValue("id"), req)
	if err != nil {
		writeAction(w, err, 0, nil)
		return
	}
	writeJSON(w, 200, res)
}

// HostRead runs one read on the case's own host and records it on the case, with its actor.
func (s *Server) HostRead(ctx context.Context, c Caller, caseID string, req HostReadRequest) (HostReadResult, error) {
	var zero HostReadResult
	if err := s.Check(ctx, c, ActHostRead); err != nil {
		return zero, err
	}
	if s.Exec == nil || s.Exec.Link == nil || s.Exec.Key == nil {
		return zero, problem(503, "host reads are not set up on this flotillad")
	}
	if c.Run == nil {
		return zero, problem(403, "a host read comes from a run's own token")
	}
	if c.Run.Shadow {
		return zero, problem(403, "a shadow run reads no host")
	}
	cs, err := s.Store.Case(ctx, caseID)
	if errors.Is(err, store.ErrNoSuchCase) {
		return zero, problem(404, "no such case")
	}
	if err != nil {
		return zero, err
	}
	if !readActionRe.MatchString(req.Action) {
		return zero, problem(400, "action: a dotted lowercase name")
	}
	if err := s.bindRead(ctx, c, cs, req.Action); err != nil {
		return zero, err
	}
	host := policy.HostOf(cs.Target)
	switch {
	case host == "":
		return zero, problem(409, "case %s is not on a host (its target is %q)", caseID, cs.Target)
	case req.Host != "" && req.Host != host:
		return zero, problem(403, "a read goes to the case's own host (%s), not %s", host, req.Host)
	case cs.Status == cases.Closed:
		return zero, problem(409, "case %s is closed", caseID)
	case !readActionRe.MatchString(req.Action):
		return zero, problem(400, "action: a dotted lowercase name")
	case len(req.Params) > 4:
		return zero, problem(400, "params: at most 4")
	}
	// a write the registry declares is never sent as a read; the host checks its own classes besides
	if s.Registry != nil {
		if _, isWrite := s.Registry.Action(req.Action); isWrite {
			return zero, problem(403, "%s is a write action: it goes through a plan", req.Action)
		}
	}
	for k, v := range req.Params {
		if !readParamRe.MatchString(k) || !readParamRe.MatchString(v) {
			return zero, problem(400, "params: plain names and values only")
		}
	}
	rnd := make([]byte, 6)
	if _, err := rand.Read(rnd); err != nil {
		return zero, err
	}
	id := fmt.Sprintf("%s-r%s", caseID, hex.EncodeToString(rnd))
	now := time.Now().UTC()
	params := req.Params
	if params == nil {
		params = map[string]string{}
	}
	raw, err := envelope.Sign(s.Exec.Key, s.Exec.KeyID, envelope.Execution{ID: id, CaseID: caseID, Host: host, Action: req.Action,
		Params: params, Approved: envelope.ApprovedRead, SignedAt: now, ExpiresAt: now.Add(ExecutionValidity)})
	if err != nil {
		return zero, err
	}
	// plan 0: a read has none
	err = s.Store.StartHostRead(ctx, store.HostExecution{ID: id, CaseID: caseID, Host: host, Action: req.Action, Envelope: raw}, MaxReadsPerCase)
	if errors.Is(err, store.ErrTooManyReads) {
		return zero, problem(429, "case %s has had its %d host reads", caseID, MaxReadsPerCase)
	}
	if err != nil {
		return zero, err
	}
	actor := c.Run.Routine
	out := HostReadResult{ExecutionID: id, Host: host}
	r, err := s.Exec.Link.Execute(ctx, host, id, raw, readWait)
	switch {
	case errors.Is(err, hostlink.ErrNotConnected):
		s.Store.EndHostExecution(ctx, id, store.ExecNotSent, 0, "", err.Error(), "")
		out.Status, out.Detail = store.ExecNotSent, err.Error()
	case err != nil:
		s.Store.EndHostExecution(ctx, id, hostexec.Unknown, 0, "", err.Error(), "")
		out.Status, out.Detail = hostexec.Unknown, err.Error()
	default:
		s.Store.EndHostExecution(ctx, id, r.Status, r.ExitCode, r.OutputSHA, r.Detail, r.ChainHead)
		out.Status, out.ExitCode, out.Output, out.OutputSHA, out.Detail = r.Status, r.ExitCode, r.Output, r.OutputSHA, r.Detail
	}
	detail := fmt.Sprintf("read %s on %s (execution %s): %s", req.Action, host, id, out.Status)
	if out.OutputSHA != "" {
		detail += ", output sha256 " + out.OutputSHA
	}
	if out.Detail != "" {
		detail += ": " + out.Detail
	}
	// the ledger is the record that a read happened: one that cannot be recorded is not reported as done
	if err := s.Store.AddCaseEvent(ctx, caseID, "host.read", actor, detail); err != nil {
		s.Log.Error("host read: recording on the case", "case", caseID, "execution", id, "err", err)
		return zero, fmt.Errorf("the read ran (execution %s: %s) but could not be recorded on the case: %w", id, out.Status, err)
	}
	s.Log.Info("host read", "case", caseID, "host", host, "action", req.Action, "execution", id, "status", out.Status, "actor", actor)
	return out, nil
}
