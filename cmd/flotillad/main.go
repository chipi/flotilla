// flotillad — the flotilla control plane: specs, scheduler, store, API.
//
//	flotillad -config /etc/flotilla/flotillad.yaml
//	flotillad -config ... -check      # load config, callers and specs, read the store's schema, then exit (a deploy gate)
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/chipi/flotilla/internal/api"
	"github.com/chipi/flotilla/internal/casetimer"
	"github.com/chipi/flotilla/internal/dispatch"
	"github.com/chipi/flotilla/internal/hook"
	"github.com/chipi/flotilla/internal/hostalert"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/mcpserver"
	"github.com/chipi/flotilla/internal/models"
	"github.com/chipi/flotilla/internal/policy"
	"github.com/chipi/flotilla/internal/prompts"
	"github.com/chipi/flotilla/internal/registry"
	"github.com/chipi/flotilla/internal/runtoken"
	"github.com/chipi/flotilla/internal/sched"
	"github.com/chipi/flotilla/internal/skills"
	"github.com/chipi/flotilla/internal/spec"
	"github.com/chipi/flotilla/internal/store"
	"github.com/chipi/flotilla/internal/telemetry"
	"github.com/chipi/flotilla/internal/ui"
	"github.com/chipi/flotilla/internal/versions"
	"github.com/chipi/flotilla/internal/worker"
)

// set at build time: -ldflags "-X main.version=sha-<7>"
var version = "dev"

// Config is one installation: where things are. Nothing here is in the public repo's specs.
type Config struct {
	Listen string `yaml:"listen"`
	// Optional: where workers' routines reach their ledger (RFC-0002 §9 step 5). It serves the ledger
	// routes and nothing else, so `listen` can stay on loopback.
	WorkerListen string `yaml:"worker_listen"`
	// Optional: where the plumbing tool calls the hooks (RFC-0014 §4.2). It serves POST /hooks/{name} and /healthz and
	// nothing else, so the plumbing's network reaches no other route; required when hooks: is set.
	HooksListen string `yaml:"hooks_listen"`
	// Optional: the operator UI's listener and the one Host it answers (ADR-0014): the pages for people
	// with a session, and /v1 for people's tokens only. Only the UI's proxy reaches it.
	UIListen      string `yaml:"ui_listen"`
	UIHost        string `yaml:"ui_host"`
	SpecsDir      string `yaml:"specs_dir"`
	StateDir      string `yaml:"state_dir"`
	Environment   string `yaml:"environment"`
	Timezone      string `yaml:"timezone"`
	VMURL         string `yaml:"vm_url"`
	OTLPTracesURL string `yaml:"otlp_traces_url"`
	// VictoriaLogs, which the UI reads for a run's and a fleet's log lines; empty = the UI shows none
	VLogsURL string `yaml:"vlogs_url"`
	// each host's metrics instance in VictoriaMetrics (node exporter), for its load on the UI: {host-01: example}
	HostMetrics map[string]string `yaml:"host_metrics"`
	// RFC-0018 §10: how often flotillad reads each connected host for its host check (default 1h; at most host_read_within), how recent a
	// read must be to count for the check's diagnose layer (default 24h), and how long a host in hosts_intermittent (laptops that sleep: the
	// check judges one that is offline as of its last contact, and no not_connected alert is raised for it) may stay offline (default 7d).
	HostReadInterval  time.Duration `yaml:"host_read_interval"`
	HostReadWithin    time.Duration `yaml:"host_read_within"`
	HostOfflineMax    time.Duration `yaml:"host_offline_max"`
	HostsIntermittent []string      `yaml:"hosts_intermittent"`
	// when the UI's morning brief is written each day, HH:MM in timezone (default 07:00)
	BriefAt string `yaml:"brief_at"`
	// approvals in Slack through one host's connector (G9, internal/api/slack.go); empty = none
	Slack *api.SlackConfig `yaml:"slack"`
	// RFC-0014 §4.2: signed inbound webhooks, each opening one case of its declared kind; empty = none
	Hooks []*hook.Hook `yaml:"hooks"`
	// RFC-0014 §4.6: who people are, read from a source on a schedule into the store's copy; empty = no directory, everyone unknown
	Directory *DirectoryConfig `yaml:"directory"`
	// a file holding the GlitchTip DSN (or SENTRY_DSN=...); empty = errors stay in the logs only
	ErrorsDSNFile string `yaml:"errors_dsn_file"`
	// Optional: a DSN file for the errors of shadow runs, a GlitchTip project of their own (its slug ends in -shadow, which the
	// triage fleet's poll leaves out). Empty: a shadow's errors go to errors_dsn_file, told apart by the shadow=1 tag and their own
	// fingerprint.
	ErrorsShadowDSNFile string                  `yaml:"errors_shadow_dsn_file"`
	CallersFile         string                  `yaml:"callers_file"`
	Workers             map[string]WorkerConfig `yaml:"workers"`
	// routines this installation does not run, whatever their spec says (e.g. an e2e stack that has no
	// real services for them). A listed id that no spec has is an error, so a typo cannot hide.
	DisabledRoutines []string `yaml:"disabled_routines"`
	// Optional: a folder of example fleets (the flotillad image carries flotilla's at /opt/flotilla/examples), read as a catalogue the
	// status API, the CLI and the UI list as examples (v2 step 5). Unset: none. Nothing in it is a routine of this installation: it is
	// never scheduled, never reaches the store, a worker or a metric, and needs no worker or model alias of this installation.
	ExamplesDir string `yaml:"examples_dir"`
	// the model aliases routines may name and their OpenAI-compatible endpoints (ADR-0004); every run gets
	// it as JSON in FLOTILLA_MODELS. Optional: without it, a routine that needs a model fails its run.
	Models *models.Config `yaml:"models"`
	// Optional: how long a case may stay detected (then an alert) or handed over (then escalated);
	// RFC-0004 §3.5. Unset: 30m and 24h.
	CaseTimers casetimer.Config `yaml:"case_timers"`
	// Optional: the registry's declarations (ADR-0011, RFC-0006 §10 step 4). Unset: the host agent's,
	// which the image carries. An installation's extension adds its own file here.
	RegistryFiles []string `yaml:"registry_files"`
	// Optional: the block library the fleets' flows pin (RFC-0016). Unset: the image's. Only a fleet with a flows folder reads it.
	BlocksDir string `yaml:"blocks_dir"`
	// Optional: the installation's values for an action's enum parameter, replacing the registry's
	// examples ({github.open_pr: {repo: [owner/repo, ...]}}). Unset: the registry's own.
	ActionEnums map[string]map[string][]string `yaml:"action_enums"`
	// Optional: the host agents' endpoint (ADR-0006). Unset: no host can enrol or connect.
	Hosts HostsConfig `yaml:"hosts"`
	// Optional: whether a worker's own token still reaches flotillad's workers' listener. "required" (the default, v2 step 5): only a run's own
	// token does, so the worker token a routine can read opens nothing, and a worker or agent that cannot carry a run's token is refused at start
	// or at link. "accept": the worker's token opens it too, as before; kept one release as the way back, and -check warns.
	RunTokens string `yaml:"run_tokens"`
	// Optional: shadow versions of routines run (v2 step 2). Off unless enabled: true. A shadow runs on its routine's shadow worker
	// (a worker declared shadow: true below), with the read environment only; queue_max bounds the case inputs that wait per version
	// (default 20); after_live starts a shadow only when its live run has ended.
	Shadows sched.ShadowConfig `yaml:"shadows"`
	// Optional: how far a routine action (ADR-0017) may go. max_autonomy is propose (the default) or auto; an action still has to earn auto
	// and its routine be at auto. Host actions keep the host executor's ceiling (propose) and repo changes never go above propose.
	RoutineActions RoutineActionsConfig `yaml:"routine_actions"`
	// Optional: the guardrails' numbers (RFC-0004 §5.3): host_per_hour (3), platform_per_hour (10), breaker_failures (3), host_incident_cases (5).
	// A number left out keeps its default.
	Limits policy.Limits `yaml:"limits"`
}

// RoutineActionsConfig is flotillad.yaml's routine_actions block.
type RoutineActionsConfig struct {
	MaxAutonomy string `yaml:"max_autonomy"`
}

// workerCapLines is -check's line per worker under run_tokens: whether it can carry a run's own token. An unreachable worker is not checked (it
// may be down for the deploy); a reachable one without the capability is reported, and refused only at a start (enforceRunTokenCaps).
func workerCapLines(ctx context.Context, cfg *Config, clients map[string]*worker.Client) []string {
	var out []string
	names := make([]string, 0, len(cfg.Workers))
	for n := range cfg.Workers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := clients[n]
		switch {
		case cfg.Workers[n].Remote != "":
			line := fmt.Sprintf("worker %s: remote; its agent's run-token capability is checked when it connects", n)
			if cfg.Workers[n].Intermittent {
				line = fmt.Sprintf("worker %s: remote, intermittent (not_connected raises no host alert); its agent's run-token capability is checked when it connects", n)
			}
			out = append(out, line)
		case c == nil:
		default:
			h, err := c.Health(ctx)
			switch {
			case err != nil:
				out = append(out, fmt.Sprintf("worker %s: not reachable, run-token capability not checked (%v)", n, err))
			case h.RunTokenCapable():
				out = append(out, fmt.Sprintf("worker %s: run-token capable", n))
			default:
				out = append(out, fmt.Sprintf("worker %s: NOT run-token capable (update it: the start refuses it under required; a deploy's up recreates a local worker first)", n))
			}
		}
	}
	if cfg.RunTokens == RunTokensAccept {
		out = append(out, "WARNING run_tokens: accept: a worker's own token opens the workers' listener; the default is required, and accept goes in the next release")
	}
	return out
}

// enforceRunTokenCaps is requireRunTokenCaps at a start, and nothing at -check: deploy.sh runs -check while the previous tag's workers still answer
// (they are recreated by `up`, after it), so a worker without the capability is the expected state of an upgrade then, and -check only reports it
// (workerCapLines). The start after `up` refuses a worker that is still old.
func enforceRunTokenCaps(ctx context.Context, cfg *Config, clients map[string]*worker.Client, check bool) error {
	if check {
		return nil
	}
	return requireRunTokenCaps(ctx, cfg, clients)
}

// requireRunTokenCaps refuses, under run_tokens: required, a reachable worker that does not say it carries run tokens: its routines would run with
// the worker's own token, which the listener no longer accepts, so every ledger call of theirs would be a 401. Update the worker, or set accept.
func requireRunTokenCaps(ctx context.Context, cfg *Config, clients map[string]*worker.Client) error {
	if cfg.RunTokens != RunTokensRequired {
		return nil
	}
	var bad []string
	for n, c := range clients {
		if h, err := c.Health(ctx); err == nil && !h.RunTokenCapable() {
			bad = append(bad, n)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("run_tokens is required and worker %s does not carry run tokens: update it to this build (or set run_tokens: accept for one release)", strings.Join(bad, ", "))
}

// loadSpecs reads what flotillad runs (the routines, from specs_dir, which the scheduler, the version reconciler, the metrics loop and every other
// consumer take from this one place) and the examples catalogue beside it, which none of them is handed: the catalogue is returned apart and the
// routines never include it.
func loadSpecs(cfg *Config) ([]*spec.Routine, map[string]spec.Fleet, *spec.Catalogue, error) {
	routines, err := spec.LoadVersions(cfg.SpecsDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("specs: %w", err)
	}
	fleets, err := spec.LoadFleets(cfg.SpecsDir, routines)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fleets: %w", err)
	}
	examples, err := loadExamples(cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("examples: %w", err)
	}
	return routines, fleets, examples, nil
}

// loadExamples reads the examples catalogue when examples_dir is set; nil when it is not.
func loadExamples(cfg *Config) (*spec.Catalogue, error) {
	if cfg.ExamplesDir == "" {
		return nil, nil
	}
	return spec.LoadExamples(cfg.ExamplesDir)
}

// examplesLine is what -check says about the examples catalogue.
func examplesLine(cfg *Config, c *spec.Catalogue) string {
	if c == nil {
		return "examples: none (examples_dir is not set)"
	}
	return fmt.Sprintf("examples: %d routines in %d fleets from %s, listed as examples and never run (no schedule, store row, worker call or metric)",
		len(c.Examples()), len(c.Fleets()), cfg.ExamplesDir)
}

// routineActionsLine is what -check says about routine_actions.max_autonomy.
func routineActionsLine(cfg *Config) string {
	if cfg.RoutineActions.MaxAutonomy == spec.AutonomyAuto {
		return "routine actions: max autonomy auto (a routine action runs without approval once its routine and the action have earned auto; host actions stay at propose)"
	}
	return "routine actions: max autonomy propose (every routine action waits for approval; unset, or set to propose)"
}

// The values of run_tokens.
const (
	RunTokensAccept   = "accept"
	RunTokensRequired = "required"
)

// defaultRegistry is the declaration flotillad's image carries for its own tag.
var defaultRegistry = []string{"/opt/flotilla/host/registry.json"}

// defaultBlocks is the block library flotillad's image carries for its own tag.
const defaultBlocks = "/opt/flotilla/blocks"

// hostReleases is where the image carries the signed host agent builds (deploy/docker/flotillad.Dockerfile).
const hostReleases = "/opt/flotilla/host-releases"

// flowLines is the flows' gate (RFC-0016): every fleet with a flows folder is expanded and its wiring checked against the
// pinned blocks and the registry, and its committed routine folders must equal the expansion. It runs at -check and at a start.
func flowLines(cfg *Config, reg *registry.Registry) ([]string, error) {
	blocks := cfg.BlocksDir
	if blocks == "" {
		blocks = defaultBlocks
	}
	return spec.CheckFlows(cfg.SpecsDir, blocks, reg.FlowActions())
}

// applyActionEnums puts the installation's enum values (action_enums) into the loaded registry, in
// sorted order so an error names the same entry every time.
func applyActionEnums(reg *registry.Registry, enums map[string]map[string][]string) error {
	actions := make([]string, 0, len(enums))
	for a := range enums {
		actions = append(actions, a)
	}
	sort.Strings(actions)
	for _, a := range actions {
		params := make([]string, 0, len(enums[a]))
		for p := range enums[a] {
			params = append(params, p)
		}
		sort.Strings(params)
		for _, p := range params {
			if err := reg.SetEnum(a, p, enums[a][p]); err != nil {
				return err
			}
		}
	}
	return nil
}

type WorkerConfig struct {
	URL       string `yaml:"url"`
	TokenFile string `yaml:"token_file"`
	// Shadow declares a shadow worker (FLOTILLA_WORKER_MODE=shadow): it runs shadow versions only, no routine names it as its worker,
	// and its token is flotillad's to call it and is never a caller of flotillad's workers' listener, so a shadow routine that reads
	// the token file it is given can do nothing with it.
	Shadow bool `yaml:"shadow"`
	// Remote is a remote worker's identity (RFC-0011): the certificate name its link connects under,
	// w-<worker>-<node>. A remote worker has no url or token: it dials the host endpoint.
	Remote string `yaml:"remote"`
	// Intermittent marks a remote worker's link as one that drops whenever its machine sleeps or a deploy restarts things: its
	// not_connected raises no host alert (no ERROR log); the Hosts page still shows it. Other alert kinds still raise. Remote only.
	Intermittent bool `yaml:"intermittent"`
}

var remoteIdentityRe = hostca.WorkerIdentityRe

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var errs []error
	if c.Listen == "" {
		errs = append(errs, errors.New("listen is required"))
	}
	if c.ExamplesDir != "" && filepath.Clean(c.ExamplesDir) == filepath.Clean(c.SpecsDir) {
		errs = append(errs, errors.New("examples_dir is the specs_dir: the catalogue is a copy of the examples beside the fleets the installation runs, not those fleets"))
	}
	if c.SpecsDir == "" || c.StateDir == "" || c.CallersFile == "" {
		errs = append(errs, errors.New("specs_dir, state_dir and callers_file are required"))
	}
	if c.Environment == "" {
		errs = append(errs, errors.New("environment is required (the installation label: operations)"))
	}
	for name, n := range map[string]int{"host_per_hour": c.Limits.HostPerHour, "platform_per_hour": c.Limits.PlatformPerHour,
		"breaker_failures": c.Limits.BreakerFailures, "host_incident_cases": c.Limits.HostIncidentCases} {
		if n < 0 {
			errs = append(errs, fmt.Errorf("limits %s %d: a positive number, or unset for the default", name, n))
		}
	}
	errs = append(errs, hook.Check(c.Hooks)...)
	if len(c.Hooks) > 0 && c.HooksListen == "" {
		errs = append(errs, errors.New("hooks need hooks_listen: their own listener, the only one the plumbing tool reaches"))
	}
	if c.UIListen != "" && c.UIHost == "" {
		errs = append(errs, errors.New("ui_listen needs ui_host: the one Host the UI answers (flotilla.<tailnet>)"))
	}
	if sl := c.Slack; sl != nil {
		if c.Hosts.Listen == "" {
			errs = append(errs, errors.New("slack needs hosts: its connector is a host agent"))
		}
		if sl.ConnectorHost == "" || sl.TeamID == "" || len(sl.Users) == 0 || sl.UIURL == "" {
			errs = append(errs, errors.New("slack needs connector_host, team_id, ui_url and at least one pinned user"))
		}
		for id, name := range sl.Users {
			if !slackUserRe.MatchString(id) || name == "" {
				errs = append(errs, fmt.Errorf("slack users: %q -> %q: a Slack user id (U…) and a flotilla user name", id, name))
			}
		}
		if sl.DailyCap < 0 || sl.DailyCap > 100 {
			errs = append(errs, fmt.Errorf("slack daily_cap %d: 0 (the default, 10) to 100", sl.DailyCap))
		}
	}
	errs = append(errs, c.validateHostRead()...)
	if c.BriefAt != "" {
		if _, err := time.Parse("15:04", c.BriefAt); err != nil {
			errs = append(errs, fmt.Errorf("brief_at %q: HH:MM, the time of day the brief is written", c.BriefAt))
		}
	}
	seenIdentity := map[string]string{}
	for name, w := range c.Workers {
		switch {
		case w.Remote != "" && (w.URL != "" || w.TokenFile != ""):
			errs = append(errs, fmt.Errorf("worker %s: remote, or url and token_file, not both", name))
		case w.Remote != "":
			if !remoteIdentityRe.MatchString(w.Remote) {
				errs = append(errs, fmt.Errorf("worker %s: remote %q: an identity w-<worker>-<node>", name, w.Remote))
			}
			if c.Hosts.Listen == "" {
				errs = append(errs, fmt.Errorf("worker %s: a remote worker needs hosts: its link dials the host endpoint", name))
			}
			if other, dup := seenIdentity[w.Remote]; dup {
				errs = append(errs, fmt.Errorf("workers %s and %s: one identity %s", other, name, w.Remote))
			}
			seenIdentity[w.Remote] = name
		case w.URL == "" || w.TokenFile == "":
			errs = append(errs, fmt.Errorf("worker %s: url and token_file are required (or remote)", name))
		}
		if w.Intermittent && w.Remote == "" {
			errs = append(errs, fmt.Errorf("worker %s: intermittent marks a remote worker's link; this worker has none", name))
		}
	}
	if c.CaseTimers.DetectedAlert < 0 || c.CaseTimers.HandedOverEscalate < 0 {
		errs = append(errs, errors.New("case_timers: a limit cannot be negative (leave it out for the default)"))
	}
	if c.CaseTimers.WatchAckSnooze < 0 {
		errs = append(errs, errors.New("case_timers: watch_ack_snooze cannot be negative (leave it out for the default)"))
	}
	for i, d := range c.CaseTimers.WatchNotify {
		if d <= 0 || (i > 0 && d <= c.CaseTimers.WatchNotify[i-1]) {
			errs = append(errs, errors.New("case_timers: watch_notify is increasing durations above 0, from the day the case began to be watched, such as [4h, 24h]"))
			break
		}
	}
	if c.Models != nil {
		if err := c.Models.Validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.Hosts.validate(); err != nil {
		errs = append(errs, err)
	}
	switch c.RunTokens {
	case "":
		c.RunTokens = RunTokensRequired
	case RunTokensAccept, RunTokensRequired:
	default:
		errs = append(errs, fmt.Errorf("run_tokens %q: required (the default) or accept (the one-release way back)", c.RunTokens))
	}
	switch c.RoutineActions.MaxAutonomy {
	case "":
		c.RoutineActions.MaxAutonomy = spec.AutonomyPropose
	case spec.AutonomyPropose, spec.AutonomyAuto:
	default:
		errs = append(errs, fmt.Errorf("routine_actions.max_autonomy %q: propose (the default) or auto", c.RoutineActions.MaxAutonomy))
	}
	if d := c.Directory; d != nil {
		if d.Source != "file" || d.Path == "" {
			errs = append(errs, fmt.Errorf("directory: source file (the only kind yet, RFC-0014 §4.6) and a path, got %q %q", d.Source, d.Path))
		}
		if d.Every == 0 {
			d.Every = time.Hour
		} else if d.Every < time.Minute {
			errs = append(errs, fmt.Errorf("directory.every %s: at least 1m", d.Every))
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s: %w", path, errors.Join(errs...))
	}
	return &c, nil
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if len(t) < 32 {
		return "", fmt.Errorf("%s: token shorter than 32 characters", path)
	}
	return t, nil
}

// checkStore is -check's look at the store: read-only, so a rollback to a binary older than the
// store dies in the check, before anything is stopped (deploy/server/deploy.sh).
func checkStore(stateDir string) error {
	return store.CheckSchema(filepath.Join(stateDir, "flotilla.db"))
}

// checkVersions is -check's look at the versions: the loaded ones against the store's recorded ones, read-only.
// A store that does not exist yet (a first deploy) or is older than the version table has nothing to freeze
// against: the check says so and goes on, and the start records what -check found.
func checkVersions(stateDir string, routines []*spec.Routine) (versions.Plan, string, error) {
	read, err := store.ReadVersions(filepath.Join(stateDir, "flotilla.db"))
	if err != nil {
		return versions.Plan{}, "", fmt.Errorf("store: %w", err)
	}
	plan, err := versions.Check(routines, read.Rows)
	if err != nil {
		return plan, "", err
	}
	switch {
	case !read.Exists:
		return plan, "versions: freeze not checked: no store yet, a first deploy (every routine's first version goes live)", nil
	case read.Schema < store.VersionsSchema:
		return plan, fmt.Sprintf("versions: freeze not checked: the store is at schema %d, older than %d (the start migrates it and records each routine's first version)", read.Schema, store.VersionsSchema), nil
	}
	return plan, fmt.Sprintf("versions: freeze checked against %d recorded versions", len(read.Rows)), nil
}

func main() {
	cfgPath := flag.String("config", "/etc/flotilla/flotillad.yaml", "config file")
	check := flag.Bool("check", false, "load config, callers and specs, print them, exit")
	testError := flag.Bool("send-test-error", false, "send one labelled ERROR to GlitchTip through the configured path, then exit")
	stationsDir := flag.String("stations", "", "print what a run of this version folder (fleets/<fleet>/<routine>/v<n>/) gets, with the load checks, and exit; needs no -config")
	modelsPath := flag.String("models", "", "with -stations: the models config (the installation's models section) the run's FLOTILLA_MODELS is cut from")
	flag.Parse()
	if *stationsDir != "" {
		if err := printStations(os.Stdout, *stationsDir, *modelsPath); err != nil {
			fmt.Fprintln(os.Stderr, "stations:", err)
			os.Exit(2)
		}
		return
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	log := telemetry.Logger(cfg.Environment, version)
	routines, fleets, examples, err := loadSpecs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	callers, err := api.LoadCallers(cfg.CallersFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "callers:", err)
		os.Exit(2)
	}
	regFiles := cfg.RegistryFiles
	if len(regFiles) == 0 {
		regFiles = defaultRegistry
	}
	reg, err := registry.Load(regFiles...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "registry:", err)
		os.Exit(2)
	}
	if err := applyActionEnums(reg, cfg.ActionEnums); err != nil {
		fmt.Fprintln(os.Stderr, "registry:", err)
		os.Exit(2)
	}
	flows, err := flowLines(cfg, reg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "flows:", err)
		os.Exit(2)
	}
	loc := time.Local
	if cfg.Timezone != "" {
		if loc, err = time.LoadLocation(cfg.Timezone); err != nil {
			fmt.Fprintln(os.Stderr, "timezone:", err)
			os.Exit(2)
		}
	}
	clients := map[string]*worker.Client{}
	runners := map[string]sched.Runner{}
	workerTokens := map[string]string{} // every worker's token: what flotillad calls it with
	var link *hostlink.Server           // the host endpoint, made here so remote workers can be its runners
	remotes := map[string]string{}
	intermittent := map[string]bool{}         // remote identities whose not_connected raises no host alert
	for _, n := range cfg.HostsIntermittent { // hosts that sleep: their agents' not_connected raises no alert either
		intermittent[n] = true
	}
	started := time.Now()
	readKick := make(chan struct{}, 1) // a host connected: the scheduled read looks at once
	if cfg.Hosts.Listen != "" {
		link = &hostlink.Server{}
	}
	for name, w := range cfg.Workers {
		if w.Remote != "" {
			runners[name] = hostlink.RemoteRunner{S: link, Worker: name}
			remotes[w.Remote] = name
			if w.Intermittent {
				intermittent[w.Remote] = true
			}
			continue
		}
		tok, err := readToken(w.TokenFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "worker", name+":", err)
			os.Exit(2)
		}
		clients[name] = worker.New(w.URL, tok)
		runners[name] = clients[name]
		workerTokens[name] = tok
	}
	if err := sharedTokenError(cfg.Workers, workerTokens); err != nil {
		fmt.Fprintln(os.Stderr, "workers:", err) // -check stops here too, before anything restarts
		os.Exit(2)
	}
	callers = listenerCallers(cfg, callers, workerTokens)
	for _, id := range cfg.DisabledRoutines {
		found := false
		for _, j := range routines {
			if j.ID() == id {
				j.Enabled, j.ConfigDisabled, found = false, true, true
			}
		}
		if !found {
			fmt.Fprintf(os.Stderr, "config: disabled_routines names %s, which no spec defines\n", id)
			os.Exit(2)
		}
	}
	if err := enforceRunTokenCaps(context.Background(), cfg, clients, *check); err != nil {
		fmt.Fprintln(os.Stderr, "workers:", err)
		os.Exit(2)
	}
	if errs := checkShadows(cfg, routines); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintln(os.Stderr, "shadows:", e)
		}
		os.Exit(2)
	}
	for _, j := range routines {
		if _, ok := runners[j.Worker]; j.Enabled && !ok {
			fmt.Fprintf(os.Stderr, "specs: %s needs worker %q, which the config does not have\n", j.ID(), j.Worker)
			os.Exit(2)
		}
		if len(j.Models) > 0 {
			if cfg.Models == nil {
				fmt.Fprintf(os.Stderr, "specs: %s names models %v, and the config has no models section\n", j.ID(), j.Models)
				os.Exit(2)
			}
			if _, err := cfg.Models.Subset(j.Models); err != nil {
				fmt.Fprintf(os.Stderr, "specs: %s: %v\n", j.ID(), err)
				os.Exit(2)
			}
		}
		if err := checkStationModels(j, cfg.Models); err != nil {
			fmt.Fprintf(os.Stderr, "specs: %v\n", err)
			os.Exit(2)
		}
	}
	if *check {
		if err := checkStore(cfg.StateDir); err != nil {
			fmt.Fprintln(os.Stderr, "store:", err)
			os.Exit(1)
		}
		plan, freeze, err := checkVersions(cfg.StateDir, routines)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		textNotes, err := checkTexts(cfg.SpecsDir, routines, plan)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		printVersions(os.Stdout, routines, plan, freeze, textNotes)
		fieldLines, err := checkRoutineFields(cfg.StateDir, routines, plan)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, l := range fieldLines {
			fmt.Println(l)
		}
		n := 0
		if cfg.Models != nil {
			n = len(cfg.Models.Aliases)
		}
		for _, a := range reg.Actions() {
			fmt.Printf("action %s\n", a)
		}
		for _, l := range flows {
			fmt.Println(l)
		}
		fmt.Println(examplesLine(cfg, examples))
		fmt.Println(signedBuildsLine(hostReleases))
		for _, line := range workerCapLines(context.Background(), cfg, clients) {
			fmt.Println(line)
		}
		fmt.Printf("run tokens: %s (every run has its own token for the workers' listener%s)\n", cfg.RunTokens,
			map[bool]string{true: "; a worker's own token opens nothing there", false: "; a worker's own token still opens it"}[cfg.RunTokens == RunTokensRequired])
		fmt.Println(routineActionsLine(cfg))
		for _, line := range hookLines(cfg, routines) {
			fmt.Println(line)
		}
		for _, line := range shadowCheckLines(cfg, routines) {
			fmt.Println(line)
		}
		dirLines, err := directoryCheckLines(cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "directory:", err)
			os.Exit(1)
		}
		for _, line := range dirLines {
			fmt.Println(line)
		}
		fmt.Printf("CHECK PASS: %d routines, %d callers, %d workers, %d model aliases, %d actions\n", len(routines), len(callers), len(clients), n, len(reg.Actions()))
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	flushErrors, err := telemetry.Errors(cfg.ErrorsDSNFile, cfg.ErrorsShadowDSNFile, cfg.Environment, version)
	if err != nil {
		log.Error("errors to GlitchTip", "err", err)
		os.Exit(1)
	}
	defer flushErrors()
	if *testError {
		if cfg.ErrorsDSNFile == "" {
			fmt.Fprintln(os.Stderr, "errors_dsn_file is not set: nothing to send to")
			os.Exit(2)
		}
		log.Error("flotillad test error (send-test-error)", "probe", time.Now().UTC().Format(time.RFC3339))
		flushErrors()
		fmt.Println("TEST ERROR SENT")
		return
	}
	shutdown, err := telemetry.Tracing(ctx, cfg.OTLPTracesURL, cfg.Environment, version)
	if err != nil {
		log.Error("tracing", "err", err)
		os.Exit(1)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(c)
	}()

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		log.Error("state dir", "err", err)
		os.Exit(1)
	}
	st, err := store.Open(filepath.Join(cfg.StateDir, "flotilla.db"))
	if err != nil {
		log.Error("store", "err", err)
		os.Exit(1)
	}
	defer st.Close()
	orphans, err := st.RunningRuns(ctx) // read before MarkInterrupted closes them
	if err != nil {
		log.Error("store", "err", err)
		os.Exit(1)
	}
	if n, err := st.MarkInterrupted(ctx); err != nil {
		log.Error("store", "err", err)
		os.Exit(1)
	} else if n > 0 {
		log.Warn("runs left running by the previous flotillad marked interrupted", "count", n)
	}
	// The versions: refuse a live or previous version whose folder changed, record the new ones, and run each routine
	// as its live version. Before anything can start a run.
	src := routines
	routines, plan, err := versions.Reconcile(ctx, st, routines)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		log.Error("versions", "err", err)
		os.Exit(2)
	}
	for _, n := range plan.Notes {
		log.Warn("versions: tolerated", "note", n)
	}
	for _, u := range plan.Updates {
		log.Warn("versions: re-recorded", "routine", u.Routine, "version", u.Version, "old_hash", u.OldHash, "new_hash", u.NewHash, "changed", u.Changed, "moved_unchanged", u.Moved)
	}
	if err := recordRoutineFields(ctx, st, log, src); err != nil {
		log.Error("routine fields", "err", err)
		os.Exit(1)
	}
	textNotes, err := checkTexts(cfg.SpecsDir, src, plan)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		log.Error("versions", "err", err)
		os.Exit(2)
	}
	for _, n := range textNotes {
		log.Warn("versions: tolerated", "note", n)
	}
	for _, j := range routines {
		for _, n := range j.Notes {
			log.Warn("spec: deprecated", "routine", j.ID(), "note", n)
		}
	}
	if fleets, err = spec.LoadFleets(cfg.SpecsDir, routines); err != nil {
		fmt.Fprintln(os.Stderr, "fleets:", err)
		os.Exit(2)
	}
	_ = st.Event(ctx, "flotillad", "flotillad", "start", version, fmt.Sprintf("%d routines", len(routines)))

	push := &telemetry.Pusher{URL: cfg.VMURL, Env: cfg.Environment, Version: version, Log: log}
	modelsJSON := ""
	if cfg.Models != nil {
		if modelsJSON, err = cfg.Models.JSON(); err != nil {
			log.Error("models: cannot encode", "err", err)
			os.Exit(2)
		}
	}
	s := &sched.Scheduler{Store: st, Workers: runners, Metrics: push, Location: loc, Log: log, ModelsJSON: modelsJSON, Models: cfg.Models,
		OTLPTracesURL: cfg.OTLPTracesURL, Environment: cfg.Environment}
	s.SetRoutines(routines)
	s.Shadows, s.Recorder = cfg.Shadows, dispatch.ShadowRecords{Store: st}
	runTokens := runtoken.New()
	s.RunTokens = runTokens
	apiSrv := &api.Server{Sched: s, Store: st, Workers: clients, Callers: callers, Version: version, Log: log, Registry: reg, SpecsDir: cfg.SpecsDir,
		RunTokens: runTokens, Limits: cfg.Limits, RoutineActionMax: cfg.RoutineActions.MaxAutonomy, Examples: examples, Hooks: hooksByName(cfg.Hooks),
		MetricsURL: cfg.VMURL, HostMetrics: cfg.HostMetrics, HostReadWithin: cfg.HostReadWithin, HostOfflineMax: cfg.HostOfflineMax, HostsIntermittent: intermittent}
	// Cases: monitors' detections open them, a handed-over case starts its kind's acting routine (pipeline
	// v1 steps 5 and 6). Set before anything can start a run.
	if cfg.Directory != nil {
		go runDirectory(ctx, cfg.Directory, st, log)
	}
	disp := &dispatch.Dispatcher{API: apiSrv, Log: log}
	s.AfterRun = disp.Detected
	srv := &http.Server{Addr: cfg.Listen, ReadHeaderTimeout: 10 * time.Second, Handler: apiSrv.Handler()}
	go func() {
		log.Info("flotillad listening", "addr", cfg.Listen, "routines", len(routines))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("listen", "err", err)
			stop()
		}
	}()
	var wsrv *http.Server
	if cfg.WorkerListen != "" {
		wsrv = &http.Server{Addr: cfg.WorkerListen, ReadHeaderTimeout: 10 * time.Second, Handler: apiSrv.WorkerHandler()}
		go func() {
			log.Info("flotillad listening for workers (the ledger)", "addr", cfg.WorkerListen)
			if err := wsrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("worker listen", "err", err)
				stop()
			}
		}()
	}
	var hsrv *http.Server
	if cfg.HooksListen != "" {
		hsrv = &http.Server{Addr: cfg.HooksListen, ReadHeaderTimeout: 10 * time.Second, Handler: apiSrv.HooksHandler()}
		go func() {
			log.Info("flotillad listening for hooks", "addr", cfg.HooksListen, "hooks", len(cfg.Hooks))
			if err := hsrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("hooks listen", "err", err)
				stop()
			}
		}()
	}
	var hostLn net.Listener
	var hostWatch *hostalert.Watcher
	if cfg.Hosts.Listen != "" {
		inter, root, err := loadHostCA(cfg.Hosts.CADir)
		if err != nil {
			log.Error("the host CA", "dir", cfg.Hosts.CADir, "err", err)
			os.Exit(1)
		}
		apiSrv.HostCA, apiSrv.HostRoot = inter, root
		if err := st.DisconnectHosts(ctx); err != nil { // no connection outlives the last flotillad
			log.Error("hosts: the store", "err", err)
			os.Exit(1)
		}
		hostWatch = &hostalert.Watcher{}
		sc := &serverCert{ca: inter, names: cfg.Hosts.ServerNames, now: time.Now}
		link.Auth, link.Log, link.TLS, link.Heartbeat = apiSrv, log, &tls.Config{GetCertificate: sc.get}, cfg.Hosts.Heartbeat
		contact := recordContact(st, log)
		link.OnContact = func(h hostlink.HostState) {
			contact(h)
			if h.Connected {
				select { // a host that connects is read at once if it is due
				case readKick <- struct{}{}:
				default:
				}
			}
		}
		link.Workers, link.Version = remotes, version
		link.RequireRunToken = cfg.RunTokens == RunTokensRequired
		// the signed host agent builds the image carries (ADR-0006 §9); none in a build without the release key
		if sigs, _ := filepath.Glob(filepath.Join(hostReleases, "*.sig")); len(sigs) > 0 {
			link.Releases = hostReleases
		}
		log.Info("host agent releases", "dir", hostReleases, "signed", link.Releases != "")
		for id, name := range remotes {
			log.Info("remote worker expected", "worker", name, "identity", id)
		}
		apiSrv.Remote = remoteWorkers(link, remotes)
		if cfg.Slack != nil {
			apiSrv.Slack = cfg.Slack
			link.OnApproval = apiSrv.RelayedAnswer
			go slackNotices(ctx, apiSrv, link, cfg.Slack.ConnectorHost, log)
			log.Info("approvals in Slack", "connector", cfg.Slack.ConnectorHost, "users", len(cfg.Slack.Users), "daily_cap", cfg.Slack.Cap())
		}
		if cfg.Hosts.SigningKeyFile != "" {
			key, err := loadSigningKey(cfg.Hosts.SigningKeyFile)
			if err != nil {
				log.Error("the execution-signing key", "file", cfg.Hosts.SigningKeyFile, "err", err)
				os.Exit(1)
			}
			apiSrv.Exec = &api.Executions{Link: link, Key: key, KeyID: cfg.Hosts.SigningKeyID}
			if err := apiSrv.RecoverExecutions(ctx); err != nil {
				log.Error("host executions: recovery", "err", err)
				os.Exit(1)
			}
			log.Info("host executions are signed", "key_id", cfg.Hosts.SigningKeyID)
		}
		hostLn, err = net.Listen("tcp", cfg.Hosts.Listen)
		if err != nil {
			log.Error("host endpoint listen", "addr", cfg.Hosts.Listen, "err", err)
			os.Exit(1)
		}
		go func() {
			log.Info("flotillad listening for host agents", "addr", cfg.Hosts.Listen, "names", cfg.Hosts.ServerNames,
				"intermediate_until", inter.Cert.NotAfter)
			if err := link.Serve(hostLn); err != nil && !errors.Is(err, net.ErrClosed) {
				log.Error("host endpoint", "err", err)
				stop()
			}
		}()
		defer link.Close()
	}
	var usrv *http.Server
	briefDone := make(chan struct{})
	if cfg.UIListen == "" {
		close(briefDone)
	}
	if cfg.UIListen != "" {
		u := &ui.Server{API: apiSrv, Host: cfg.UIHost, Log: log, LogsURL: cfg.VLogsURL, Fleets: fleets, SpecsDir: cfg.SpecsDir,
			MetricsURL: cfg.VMURL, HostMetrics: cfg.HostMetrics, BriefAt: cfg.BriefAt,
			MCP: (&mcpserver.Server{API: apiSrv, Version: version}).Handler()}
		go func() {
			defer close(briefDone)
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				if err := u.WriteBriefIfDue(ctx); err != nil {
					log.Error("writing the brief", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
		usrv = &http.Server{Addr: cfg.UIListen, Handler: u.Handler(), ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
		go func() {
			log.Info("flotillad listening for the UI", "addr", cfg.UIListen, "host", cfg.UIHost)
			if err := usrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("ui listen", "err", err)
				stop()
			}
		}()
	}
	// The workers and the links are set up: stop what the previous flotillad left running and free its
	// cases, before anything can dispatch.
	if err := s.SweepShadows(ctx); err != nil {
		log.Error("shadow sweep", "err", err)
	}
	if err := s.RecoverInterrupted(ctx, orphans); err != nil {
		log.Error("recovering the interrupted runs", "err", err)
		os.Exit(1)
	}
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		var wg sync.WaitGroup
		if hostWatch != nil {
			wg.Add(1)
			go func() { defer wg.Done(); pushHostChecks(ctx, push, apiSrv, log) }()
		}
		if apiSrv.Exec != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runScheduledReads(ctx, apiSrv, &api.ReadSchedule{Interval: cfg.HostReadInterval}, readKick)
			}()
		}
		wg.Wait()
	}()
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		heartbeat(ctx, push, s, st, cfg.StateDir, cfg.CaseTimers, hostWatch, hostLimits(intermittent, version, hostReleases, started), log)
	}()
	dispDone := make(chan struct{})
	go func() { defer close(dispDone); disp.Loop(ctx, 15*time.Second) }()

	s.Loop(ctx)
	// The heartbeat and the dispatcher's runs must finish before the deferred st.Close: a backup cut off
	// by the close logged "sql: database is closed" (2026-11-11, a flotillad whose loop ended at once).
	stop()
	<-hbDone
	<-hostDone
	<-dispDone
	<-briefDone
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	if hsrv != nil {
		_ = hsrv.Shutdown(sctx)
	}
	if wsrv != nil {
		_ = wsrv.Shutdown(sctx)
	}
	if usrv != nil {
		_ = usrv.Shutdown(sctx)
	}
	if hostLn != nil {
		hostLn.Close()
		// the links' handlers record their drop in the store: they end here, before the deferred st.Close ("host contact: the store":
		// sql: database is closed, 24 ERRORs at deploys)
		link.Close()
	}
	_ = st.Event(context.Background(), "flotillad", "flotillad", "stop", version, "")
	log.Info("flotillad exit")
}

// heartbeat pushes flotilla_up and each routine's freshness and last success every minute, checks open
// cases against their stuck-state limits, and takes one backup of the store per day
// (state_dir/backup/flotilla-<day>.db, the last 7 kept).
func heartbeat(ctx context.Context, push *telemetry.Pusher, s *sched.Scheduler, st *store.Store, stateDir string, timers casetimer.Config,
	hostWatch *hostalert.Watcher, hostLim hostalert.Limits, log *slog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if hostWatch != nil {
			watchHosts(ctx, st, hostWatch, s.Clock(), hostLim, log)
		}
		push.Up()
		ps := st.Pools()
		push.StorePools(ps.ReadWaits, ps.WriteWaits, ps.ReadWaitSec, ps.WriteWaitSec)
		pushRoutineMetrics(ctx, push, s, st)
		pushCaseMetrics(ctx, push, st, log)
		if err := casetimer.Run(ctx, st, s.Clock(), timers, log, s.CaseHold); err != nil {
			log.Error("case timers", "err", err)
		}
		backup(ctx, st, stateDir, s.Clock().In(s.Location).Format("2006-01-02"), log)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// remoteWorkers is every configured remote worker's link: what the host endpoint has seen of it, or for one not seen since flotillad
// started, its name and identity alone.
func remoteWorkers(link *hostlink.Server, remotes map[string]string) func() []api.RemoteWorker {
	return func() []api.RemoteWorker {
		seen := map[string]hostlink.WorkerState{}
		for _, w := range link.WorkerStates() {
			seen[w.Worker] = w
		}
		out := make([]api.RemoteWorker, 0, len(remotes))
		for id, name := range remotes {
			w := seen[name]
			out = append(out, api.RemoteWorker{Worker: name, Identity: id, Version: w.Version, Refused: w.Refused, Connected: w.Connected})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Worker < out[j].Worker })
		return out
	}
}

// pushCaseMetrics pushes the open cases and the cases' moves, by fleet (telemetry.Pusher.Cases), and the ledger's live decisions by
// fleet (Pusher.Ledger), what a fleet that files through the ledger did. An empty label (an opening's
// from, a non-closing move's resolution) is left off its sample.
func pushCaseMetrics(ctx context.Context, push *telemetry.Pusher, st *store.Store, log *slog.Logger) {
	open, moves, err := st.CaseMetrics(ctx)
	if err != nil {
		log.Error("case metrics", "err", err)
		push.StoreError("case_metrics")
		return
	}
	labels := func(kv ...string) map[string]string {
		l := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] != "" {
				l[kv[i]] = kv[i+1]
			}
		}
		return l
	}
	o := make([]telemetry.Series, len(open))
	for i, c := range open {
		o[i] = telemetry.Series{Labels: labels("fleet", c.Fleet, "kind", c.Kind, "status", c.Status), V: float64(c.N)}
	}
	m := make([]telemetry.Series, len(moves))
	for i, c := range moves {
		m[i] = telemetry.Series{Labels: labels("fleet", c.Fleet, "kind", c.Kind, "from", c.From, "to", c.To, "by", c.By,
			"resolution", c.Resolution), V: float64(c.N)}
	}
	push.Cases(o, m)
	lc, err := st.LedgerMetrics(ctx)
	if err != nil {
		log.Error("ledger metrics", "err", err)
		push.StoreError("ledger_metrics")
		return
	}
	l := make([]telemetry.Series, len(lc))
	for i, c := range lc {
		l[i] = telemetry.Series{Labels: labels("fleet", c.Fleet, "disposition", c.Disposition), V: float64(c.N)}
	}
	push.Ledger(l)
}

// pushRoutineMetrics pushes each enabled routine's freshness and last success: the routines the scheduler holds, and nothing else (the
// examples catalogue is not the scheduler's, so an example never has a series).
func pushRoutineMetrics(ctx context.Context, push *telemetry.Pusher, s *sched.Scheduler, st *store.Store) {
	for _, j := range s.Routines() {
		if !j.Enabled {
			continue
		}
		// a routine on cases has no freshness; a STOPped or paused one is not stale, it is held: no freshness
		// pushed, so the stale alert (which needs it) stays quiet for it and a real stale routine stands out
		if held, err := s.Held(ctx, j); j.Fresh > 0 && err == nil && !held {
			push.Freshness(j.ID(), j.Fresh)
		}
		if at, err := st.LastSuccess(ctx, j.ID()); err == nil {
			push.LastSuccess(j.ID(), at)
		}
	}
}

func backup(ctx context.Context, st *store.Store, stateDir, day string, log *slog.Logger) {
	dir := filepath.Join(stateDir, "backup")
	path := filepath.Join(dir, "flotilla-"+day+".db")
	if _, err := os.Stat(path); err == nil {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Error("backup", "err", err)
		return
	}
	// Written under a temporary name and renamed when complete: a backup cut off part way must not
	// leave a file under the day's name, which would count as today's backup.
	tmp := path + ".partial"
	_ = os.Remove(tmp)
	if err := st.Backup(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		log.Error("backup", "err", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		log.Error("backup", "err", err)
		return
	}
	log.Info("store backed up", "path", path)
	if n, err := st.PruneSessions(ctx); err != nil { // once a day, with the backup (ADR-0014)
		log.Error("prune sessions", "err", err)
	} else if n > 0 {
		log.Info("sessions pruned", "n", n)
	}
	old, _ := filepath.Glob(filepath.Join(dir, "flotilla-*.db"))
	for len(old) > 7 {
		_ = os.Remove(old[0])
		old = old[1:]
	}
}

var slackUserRe = regexp.MustCompile(`^[UW][A-Z0-9]{6,20}$`)

// slackNotices sends each plan waiting for a person, and each due notice of a watched case, to the Slack connector,
// every 15 seconds; an ask is marked sent only once its host took it. The first offer of each is logged, taken or not.
func slackNotices(ctx context.Context, a *api.Server, link *hostlink.Server, host string, log *slog.Logger) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	offered, held := map[string]bool{}, map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		ns, err := a.SlackNotices(ctx)
		if err != nil {
			log.Error("slack notices", "err", err)
			continue
		}
		open := map[string]bool{}
		for _, n := range ns {
			open[n.Nonce] = true
		}
		for id := range offered { // an ask that is no longer open is forgotten
			if !open[id] {
				delete(offered, id)
				delete(held, id)
			}
		}
		for _, n := range ns {
			if !offered[n.Nonce] {
				offered[n.Nonce] = true
				log.Info("slack ask offered", "case", n.Case, "kind", n.Kind, "repeat", n.Repeat, "host", host)
			}
			if err := link.Notify(host, n); errors.Is(err, hostlink.ErrNotSupported) {
				// an agent from before notices: held unsent until one that reads them connects
				if !held[n.Nonce] {
					held[n.Nonce] = true
					log.Warn("slack notice held: the connector host's agent cannot read notices; upgrade it", "case", n.Case, "host", host)
				}
				continue
			} else if err != nil {
				break // the connector is not connected: the next tick tries again
			}
			delete(held, n.Nonce)
			if err := a.Store.MarkAskSent(ctx, n.Nonce); err != nil {
				log.Error("slack notices", "err", err)
			}
		}
	}
}

// checkTexts checks the skills and prompts of every version that can run (live, previous, shadow): a missing
// or refused one stops a start or a deploy. A retired version keeps history only, so what is wrong with its
// texts is a note.
func checkTexts(specsDir string, routines []*spec.Routine, plan versions.Plan) ([]string, error) {
	run := plan.Runnable(routines)
	var errs []error
	if err := skills.Check(specsDir, run); err != nil {
		errs = append(errs, fmt.Errorf("skills: %w", err))
	}
	if err := prompts.Check(specsDir, run); err != nil {
		errs = append(errs, fmt.Errorf("prompts: %w", err))
	}
	var notes []string
	for _, r := range plan.RetiredLoaded(routines) {
		if err := skills.Check(specsDir, []*spec.Routine{r}); err != nil {
			notes = append(notes, fmt.Sprintf("%s v%d is retired and its skills do not resolve: %v", r.ID(), r.Version, err))
		}
		if err := prompts.Check(specsDir, []*spec.Routine{r}); err != nil {
			notes = append(notes, fmt.Sprintf("%s v%d is retired and its prompts do not resolve: %v", r.ID(), r.Version, err))
		}
	}
	return notes, errors.Join(errs...)
}

// printVersions is -check's report of the routines and their versions: one line per routine as it will run, the
// freeze line, each flat v1 that will be re-recorded (the deploy repeats those lines as its proof), and the notes the
// freeze tolerates. The deploy greps "versions: " lines, so each of them starts with it.
func printVersions(w io.Writer, routines []*spec.Routine, plan versions.Plan, freeze string, textNotes []string) {
	for _, j := range versions.Bound(routines, plan) {
		fmt.Fprintf(w, "%-24s enabled=%-5v worker=%-8s every=%-6s autonomy=%-7s spec=%s version=v%d versions=%s\n", j.ID(), j.Enabled, j.Worker, j.Every, j.Autonomy, j.Hash,
			j.Version, plan.States(j.ID()))
		for _, n := range j.Notes {
			fmt.Fprintf(w, "note %s: %s\n", j.ID(), n)
		}
	}
	fmt.Fprintln(w, freeze)
	for _, u := range plan.Updates {
		fmt.Fprintln(w, "versions:", u.Line())
	}
	for _, n := range plan.Notes {
		fmt.Fprintln(w, "note versions:", n)
	}
	for _, n := range textNotes {
		fmt.Fprintln(w, "note versions:", n)
	}
}
