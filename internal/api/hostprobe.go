package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/chipi/flotilla/internal/envelope"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/store"
)

// RFC-0018 §10: the probe read. An operator asks a host for one of its read actions by name, to prove the diagnose
// layer end to end. It is signed like a case's read (Approved: read) and the host decides as it does for any read
// (its read_ceiling, its allowlist's class, its rate limit). ActHosts: never an agent, never a run, and no MCP tool.

func (s *Server) hostProbe(w http.ResponseWriter, r *http.Request, c Caller) {
	var req HostReadRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "a JSON body {action, params}"})
		return
	}
	res, err := s.HostProbe(r.Context(), c, "api", r.PathValue("name"), req)
	if err != nil {
		writeAction(w, err, 0, nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, res)
}

// HostProbe runs one read on host for an operator and records it as an execution with no case and a host.probe event.
func (s *Server) HostProbe(ctx context.Context, c Caller, via, host string, req HostReadRequest) (HostReadResult, error) {
	var zero HostReadResult
	if err := s.Check(ctx, c, ActHosts); err != nil {
		return zero, err
	}
	if c.Run != nil {
		return zero, problem(403, "a probe read is an operator's")
	}
	if s.Exec == nil || s.Exec.Link == nil || s.Exec.Key == nil {
		return zero, problem(503, "host reads are not set up on this flotillad")
	}
	switch {
	case !readActionRe.MatchString(req.Action):
		return zero, problem(400, "action: a dotted lowercase name")
	case len(req.Params) > 4:
		return zero, problem(400, "params: at most 4")
	}
	for k, v := range req.Params {
		if !readParamRe.MatchString(k) || !readParamRe.MatchString(v) {
			return zero, problem(400, "params: plain names and values only")
		}
	}
	if s.Registry != nil {
		if _, isWrite := s.Registry.Action(req.Action); isWrite {
			return zero, problem(403, "%s is a write action: it goes through a plan", req.Action)
		}
	}
	hs, err := s.Store.Hosts(ctx)
	if err != nil {
		return zero, err
	}
	var h *store.Host
	for i := range hs {
		if hs[i].Name == host {
			h = &hs[i]
		}
	}
	switch {
	case h == nil || hostca.WorkerIdentityRe.MatchString(host):
		return zero, problem(404, "no such host")
	case h.RevokedAt != nil || h.EnrolledAt == nil:
		return zero, problem(409, "%s is revoked or not enrolled", host)
	}
	// what the agent reported is for people, never a decision the host relies on; it only spares a probe of a write
	// or of something the host does not list
	var as []hostwire.AllowedAction
	if h.Allowlist != "" && json.Unmarshal([]byte(h.Allowlist), &as) == nil {
		found := false
		for _, a := range as {
			if a.Name == req.Action {
				found = true
				if a.Class != "" && a.Class != "read" {
					return zero, problem(403, "%s is a %s action on %s: it goes through a plan", req.Action, a.Class, host)
				}
			}
		}
		if !found {
			return zero, problem(404, "%s lists no action %s", host, req.Action)
		}
	}
	out, err := s.sendHostRead(ctx, host, req.Action, req.Params, "probe-")
	if err != nil {
		return zero, err
	}
	id := out.ExecutionID
	detail := fmt.Sprintf("probe read %s on %s (execution %s): %s", req.Action, host, id, out.Status)
	if out.OutputSHA != "" {
		detail += ", output sha256 " + out.OutputSHA
	}
	if out.Detail != "" {
		detail += ": " + out.Detail
	}
	if err := s.Store.Event(ctx, c.Name, via, "host.probe", "host:"+host, detail); err != nil {
		s.Log.Error("host probe: recording the event", "host", host, "execution", id, "err", err)
		return zero, fmt.Errorf("the probe ran (execution %s: %s) but could not be recorded: %w", id, out.Status, err)
	}
	s.Log.Info("host probe", "host", host, "action", req.Action, "execution", id, "status", out.Status, "by", c.Name)
	return out, nil
}

// sendHostRead is what a read is, whoever asks for it: signed as a read (the host decides as it does for any read), recorded as an
// execution with no case and a host, sent on the link, and its result recorded. The caller has checked who may ask and what it asks for.
func (s *Server) sendHostRead(ctx context.Context, host, action string, params map[string]string, idPrefix string) (HostReadResult, error) {
	var zero HostReadResult
	rnd := make([]byte, 6)
	if _, err := rand.Read(rnd); err != nil {
		return zero, err
	}
	id := idPrefix + hex.EncodeToString(rnd)
	now := time.Now().UTC()
	if params == nil {
		params = map[string]string{}
	}
	raw, err := envelope.Sign(s.Exec.Key, s.Exec.KeyID, envelope.Execution{ID: id, Host: host, Action: action,
		Params: params, Approved: envelope.ApprovedRead, SignedAt: now, ExpiresAt: now.Add(ExecutionValidity)})
	if err != nil {
		return zero, err
	}
	if err := s.Store.StartHostProbe(ctx, store.HostExecution{ID: id, Host: host, Action: action, Envelope: raw}); err != nil {
		return zero, err
	}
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
	return out, nil
}
