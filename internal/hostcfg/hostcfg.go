// Package hostcfg is a host's own config for its host agent (ADR-0006 §5): what this host allows, how
// often, and up to which autonomy, whatever flotillad signs (security T14). It is root-owned on the host,
// reviewed in the installation's private git, and changed only by a reviewed deploy. The sudoers lines
// the agent's user needs are generated from it (Sudoers), never written by hand.
//
// An action is an exact argv. A parameter replaces one whole argv element ("{name}"), never part of one,
// and nothing runs through a shell. A privileged command (argv starting with /usr/bin/sudo) takes only
// enum parameters: the generator writes one sudoers line per allowed value, with absolute paths, and
// refuses any element sudoers would read as a wildcard or a special character. A pattern parameter is
// allowed only for an unprivileged command, which the agent checks itself.
package hostcfg

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Sudo is the only privileged entry point: argv[0] of a privileged command.
const Sudo = "/usr/bin/sudo"

type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"30m\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Param is a parameter of an action on this host. "this_host": the execution names this host (it is
// never substituted into argv). "enum": one of Values. "pattern": matches Pattern, unprivileged only.
type Param struct {
	Kind    string   `json:"kind"`
	Values  []string `json:"values,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
}

// PreKinds are the precondition kinds the agent can check (internal/hostexec), each with its exact
// arguments; a config naming another is refused at load, not found out at execution.
var PreKinds = map[string][]string{
	"launchd_not_running":   {"label"},
	"disk_free_ratio_below": {"path", "ratio"},
	"path_exists":           {"path"},
}

var pathArgRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,199}$`)

// PathArg is a precondition's path: absolute and clean (no .., no //, no space or quote), the only paths a host's
// config may name for a read.
func PathArg(p string) (string, error) {
	if !pathArgRe.MatchString(p) || strings.Contains(p, "..") || strings.Contains(p, "//") {
		return "", fmt.Errorf("path %q: a clean absolute path (letters, digits and . _ / -)", p)
	}
	return p, nil
}

// DiskRatioArgs reads disk_free_ratio_below's arguments: a clean absolute path and a ratio above 0 and at most 1 (a
// fraction of the filesystem's size, 0.15 for 15%).
func DiskRatioArgs(args map[string]string) (string, float64, error) {
	path, err := PathArg(args["path"])
	if err != nil {
		return "", 0, err
	}
	r, err := strconv.ParseFloat(args["ratio"], 64)
	if err != nil || math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 || r > 1 {
		return "", 0, fmt.Errorf("ratio %q: a fraction above 0 and at most 1, such as 0.15", args["ratio"])
	}
	return path, r, nil
}

// Pre is a local precondition the agent checks before it runs (ADR-0006 §7).
type Pre struct {
	Kind string            `json:"kind"`
	Args map[string]string `json:"args,omitempty"`
}

// DefaultReadsPerHour is the host-wide cap on reads when the config sets none.
const DefaultReadsPerHour = 30

// Classes of an action (ADR-0006 amendment, RFC-0018 §4): a write is a plan; a read runs with no plan and no
// approval when the host's read ceiling is auto, so it may change nothing.
const (
	ClassRead  = "read"
	ClassWrite = "write"
)

type Action struct {
	Class   string           `json:"class,omitempty"` // read or write; write when absent
	Argv    []string         `json:"argv"`
	Params  map[string]Param `json:"params"`
	PerHour int              `json:"per_hour"`
	Timeout Duration         `json:"timeout"`
	Pre     []Pre            `json:"pre"`
}

// Config is the whole file.
type Config struct {
	Host        string `json:"host"`
	User        string `json:"user"`                   // the agent's own user (_flotilla on macOS)
	Ceiling     string `json:"ceiling"`                // the highest autonomy this host accepts
	ReadCeiling string `json:"read_ceiling,omitempty"` // auto: this host runs its reads; off (also when absent): it runs none
	// ReadsPerHour caps every read of the host together, whatever each action's own limit (default DefaultReadsPerHour).
	ReadsPerHour int `json:"reads_per_hour,omitempty"`
	// ReadFilesDir is a directory of files a root-owned timer writes for reads to print (an engine's usage, say): the one
	// place beside /var/log and a few /proc and /sys files that cat, head, tail and wc may open.
	ReadFilesDir string            `json:"read_files_dir,omitempty"`
	SigningKeys  map[string]string `json:"signing_keys"` // key id -> base64 Ed25519 public key (two during a rotation)
	Actions      map[string]Action `json:"actions"`
	// The Slack connector (ADR-0006 §1, decided 4): only on the host flotillad names connector_host.
	Slack *SlackConnector `json:"slack,omitempty"`

	keys  map[string]ed25519.PublicKey
	agent AgentPaths // the running agent's own files (from its flags), which no read opens
	rc    readCtx    // what a read's paths are checked against, set by validate
}

// SlackConnector is where the connector's credentials are (mode-600 files the agent's user reads) and
// the channel it posts plans in. The tokens never enter the config itself.
type SlackConnector struct {
	BotTokenFile string `json:"bot_token_file"` // xoxb-…, for chat.postMessage and chat.update
	AppTokenFile string `json:"app_token_file"` // xapp-…, connections:write, for Socket Mode
	Channel      string `json:"channel"`        // the channel id (C…)
}

var channelRe = regexp.MustCompile(`^[CG][A-Z0-9]{6,20}$`)

var (
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	userRe   = regexp.MustCompile(`^_?[a-z][a-z0-9_-]{0,31}$`)
	actionRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	keyIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	placeRe  = regexp.MustCompile(`^\{([a-z][a-z0-9_]*)\}$`)
	// what a privileged argv element (and an enum value reaching one) may hold: no sudoers wildcard
	// (* ? [ ] !), no separator or escape (, : = \), no whitespace, no quotes
	safeRe = regexp.MustCompile(`^[A-Za-z0-9._/@%+-]+$`)
)

// Load reads and validates a host's config; every problem is named.
func Load(path string) (*Config, error) { return LoadWith(path, DefaultAgentPaths) }

// LoadWith loads the config with the agent's own paths, which no read may open.
func LoadWith(path string, ap AgentPaths) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseWith(raw, ap)
}

// Parse validates a config for an agent on its default paths.
func Parse(raw []byte) (*Config, error) { return ParseWith(raw, DefaultAgentPaths) }

// AgentPaths are where the running agent keeps its own files, from its flags: no read opens any of them.
type AgentPaths struct {
	State string // the state directory (the key, the certificate, the executions store)
	Audit string // the audit log file
	Key   string // the agent's key file
}

// DefaultAgentPaths are the agent's flag defaults: Parse and Load protect these, so no caller loads reads unprotected.
var DefaultAgentPaths = AgentPaths{State: "/var/db/flotilla-host", Audit: "/var/log/flotilla-host/audit.jsonl"}

func ParseWith(raw []byte, ap AgentPaths) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("host config: %w", err)
	}
	c.agent = ap
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("host config: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	if !nameRe.MatchString(c.Host) {
		bad("host %q: a lowercase name such as host-01", c.Host)
	}
	if !userRe.MatchString(c.User) || c.User == "root" {
		bad("user %q: the agent's own user, not root", c.User)
	}
	if c.Ceiling == "shadow" {
		c.Ceiling = "record" // the old name of the lowest level, still in the hosts' installed configs
	}
	switch c.Ceiling {
	case "record", "propose", "auto":
	default:
		bad("ceiling must be record, propose or auto")
	}
	if c.ReadsPerHour == 0 {
		c.ReadsPerHour = DefaultReadsPerHour
	} else if c.ReadsPerHour < 0 {
		bad("reads_per_hour must be at least 1")
	}
	switch c.ReadCeiling {
	case "":
		c.ReadCeiling = "off"
	case "auto", "off":
	default:
		bad("read_ceiling must be auto or off")
	}
	if len(c.SigningKeys) == 0 || len(c.SigningKeys) > 2 {
		bad("signing_keys: one, or two during a rotation")
	}
	c.keys = map[string]ed25519.PublicKey{}
	for id, b64 := range c.SigningKeys {
		k, err := base64.StdEncoding.DecodeString(b64)
		if !keyIDRe.MatchString(id) || err != nil || len(k) != ed25519.PublicKeySize {
			bad("signing key %q: an id and a base64 Ed25519 public key", id)
			continue
		}
		c.keys[id] = ed25519.PublicKey(k)
	}
	if len(c.Actions) == 0 {
		bad("actions: none allowed")
	}
	if sc := c.Slack; sc != nil {
		if !filepath.IsAbs(sc.BotTokenFile) || !filepath.IsAbs(sc.AppTokenFile) || sc.BotTokenFile == sc.AppTokenFile {
			bad("slack: bot_token_file and app_token_file are two absolute paths")
		}
		if !channelRe.MatchString(sc.Channel) {
			bad("slack: channel %q: a channel id such as C0123456789", sc.Channel)
		}
	}
	rc := readCtx{filesDir: c.ReadFilesDir}
	rc.protected, rc.prefixes = c.agent.protected()
	if sc := c.Slack; sc != nil {
		rc.protected = append(rc.protected, withResolved([]string{sc.BotTokenFile, sc.AppTokenFile})...)
	}
	defer func() { c.rc = rc }()
	if c.ReadFilesDir != "" {
		if err := checkFilesDir(c.ReadFilesDir, rc.protected); err != nil {
			errs = append(errs, err)
			rc.filesDir = ""
		}
	}
	for name, a := range c.Actions {
		if a.Class == "" {
			a.Class = ClassWrite
			c.Actions[name] = a
		}
		if err := validAction(name, a, rc); err != nil {
			errs = append(errs, fmt.Errorf("action %s: %w", name, err))
		}
		if a.Class == ClassRead && (c.agent.State == "" || c.agent.Audit == "") {
			bad("action %s: a read needs the agent's state and audit paths, which no read may open", name)
		}
	}
	return errors.Join(errs...)
}

// Privileged reports whether the action runs through sudo.
func (a Action) Privileged() bool { return len(a.Argv) > 0 && a.Argv[0] == Sudo }

// IsRead reports whether the action is a read (a loaded config has every class set).
func (a Action) IsRead() bool { return a.Class == ClassRead }

// A read is an allowlist shape, not a denylist: a command that is not a shell, an interpreter or a launcher
// of other commands, literal arguments of safe characters only, and enum values that are not options. It may
// not run as another user, nor reach a container engine: an engine's socket (or its group) is root on the
// host. All matching is on lower case.
var (
	escalators = set("sudo", "sudo-rs", "sudoedit", "doas", "su", "pkexec", "runuser", "run0")
	engines    = set("docker", "dockerd", "docker-compose", "podman", "nerdctl", "ctr", "crictl", "containerd")
	// commands that run another command or open a shell, so the argv the config shows is not what runs
	launchers = set("sh", "bash", "dash", "zsh", "ksh", "csh", "tcsh", "fish", "ash", "mksh", "env", "xargs", "find", "nsenter",
		"systemd-run", "machinectl", "chroot", "setpriv", "gosu", "ssh", "busybox", "toybox", "awk", "gawk", "mawk", "nawk", "tclsh", "osascript", "pwsh")
	// interpreters, by name prefix (python3.12, perl5.38)
	interpreters = []string{"python", "perl", "ruby", "node", "php", "lua"}
	sockets      = []string{"docker.sock", "containerd.sock", "podman.sock", "crio.sock"}
	badFlags     = set("-exec", "--exec", "-execdir", "-ok")
	wordRe       = regexp.MustCompile(`[A-Za-z0-9_./-]+`)
)

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

// forbiddenInRead names why an argv element or enum value may not appear in a read, or "": an engine's socket,
// or a word that names an escalator or an engine, as a command or inside a longer string.
func forbiddenInRead(el string) string {
	l := strings.ToLower(el)
	for _, s := range sockets {
		if strings.Contains(l, s) {
			return "a container engine's socket"
		}
	}
	for _, w := range wordRe.FindAllString(l, -1) {
		switch b := filepath.Base(w); {
		case escalators[b]:
			return "privilege escalation (" + b + ")"
		case engines[b]:
			return "a container engine (" + b + ")"
		}
	}
	return ""
}

// forbiddenCommand names why a command (its resolved base name) may not be a read's, or "".
func forbiddenCommand(base string) string {
	b := strings.ToLower(base)
	switch {
	case escalators[b]:
		return "privilege escalation (" + b + ")"
	case engines[b]:
		return "a container engine (" + b + ")"
	case launchers[b]:
		return b + " runs other commands"
	}
	for _, p := range interpreters {
		if strings.HasPrefix(b, p) {
			return "an interpreter (" + b + ")"
		}
	}
	return ""
}

// MaxReadTimeout bounds a read's timeout: flotillad's caller waits for it.
const MaxReadTimeout = time.Minute

func validRead(a Action, rc readCtx) error {
	var errs []error
	bad := func(f string, x ...any) { errs = append(errs, fmt.Errorf(f, x...)) }
	if a.Privileged() {
		bad("a read runs no %s", Sudo)
	}
	if len(a.Argv) > 0 {
		cmd := a.Argv[0]
		if !strings.HasPrefix(cmd, "/") || filepath.Clean(cmd) != cmd {
			bad("argv[0] %q: a clean absolute path", cmd)
		} else if _, _, real, err := resolveReadTool(cmd); err != nil {
			bad("%v", err)
		} else {
			// the name it is called and the name it is: a link to sudo is sudo
			for _, n := range []string{filepath.Base(cmd), filepath.Base(real)} {
				if why := forbiddenCommand(n); why != "" {
					bad("argv[0] %q: a read runs no command that is %s", cmd, why)
				}
			}
			if err := checkReadArgv(a, rc); err != nil {
				bad("%v", err)
			}
		}
	}
	for i, el := range a.Argv {
		if placeRe.MatchString(el) {
			continue // a parameter: its values are checked below
		}
		if !readSafeRe.MatchString(el) {
			bad("argv[%d] %q: a read's literal holds only letters, digits and . _ / @ %% + = , -", i, el)
		}
		if badFlags[strings.ToLower(el)] {
			bad("argv[%d] %q: a read runs no option that executes another command", i, el)
		}
		if why := forbiddenInRead(el); why != "" {
			bad("argv[%d] %q: a read runs no %s", i, el, why)
		}
	}
	for pname, p := range a.Params {
		if p.Kind != "enum" {
			bad("parameter %s: a read takes no parameter but an enum the config lists", pname)
			continue
		}
		for _, v := range p.Values {
			switch {
			case strings.HasPrefix(v, "-"):
				bad("parameter %s value %q: a read's value is never an option", pname, v)
			case !readSafeRe.MatchString(v):
				bad("parameter %s value %q: letters, digits and . _ / @ %% + = , - only", pname, v)
			case badFlags[strings.ToLower(v)]:
				bad("parameter %s value %q: no option that executes another command", pname, v)
			}
			if why := forbiddenInRead(v); why != "" {
				bad("parameter %s value %q: a read runs no %s", pname, v, why)
			}
		}
	}
	if time.Duration(a.Timeout) > MaxReadTimeout {
		bad("timeout: a read is at most %s", MaxReadTimeout)
	}
	return errors.Join(errs...)
}

func validAction(name string, a Action, rc readCtx) error {
	var errs []error
	bad := func(f string, x ...any) { errs = append(errs, fmt.Errorf(f, x...)) }
	switch a.Class {
	case ClassRead:
		if err := validRead(a, rc); err != nil {
			errs = append(errs, err)
		}
	case ClassWrite:
	default:
		bad("class must be read or write")
	}
	if !actionRe.MatchString(name) {
		bad("the name must be dotted lowercase words")
	}
	if len(a.Argv) == 0 || !strings.HasPrefix(a.Argv[0], "/") {
		bad("argv[0] must be an absolute path")
	}
	priv := a.Privileged()
	if priv {
		// sudo -n [-u USER] /absolute/command ...: nothing else before the command
		rest := a.Argv[1:]
		if len(rest) == 0 || rest[0] != "-n" {
			bad("a privileged command is %s -n [-u user] /absolute/command ...", Sudo)
		} else {
			rest = rest[1:]
			if len(rest) >= 2 && rest[0] == "-u" {
				if !userRe.MatchString(rest[1]) {
					bad("sudo -u %q: a user name", rest[1])
				}
				rest = rest[2:]
			}
			if len(rest) == 0 || !strings.HasPrefix(rest[0], "/") {
				bad("the command after sudo must be an absolute path")
			}
		}
	}
	used := map[string]bool{}
	for i, el := range a.Argv {
		if m := placeRe.FindStringSubmatch(el); m != nil {
			used[m[1]] = true
			p, ok := a.Params[m[1]]
			switch {
			case !ok:
				bad("argv[%d] names parameter %s, which is not declared", i, m[1])
			case p.Kind == "this_host":
				bad("argv[%d]: a this_host parameter is checked, never substituted", i)
			}
			continue
		}
		if strings.ContainsAny(el, "{}") {
			bad("argv[%d] %q: a parameter is a whole element, {name}", i, el)
		}
		if priv && !safeRe.MatchString(el) {
			bad("argv[%d] %q: a privileged element holds no wildcard, separator, space or quote", i, el)
		}
	}
	for pname, p := range a.Params {
		switch p.Kind {
		case "this_host":
		case "enum":
			if len(p.Values) == 0 {
				bad("parameter %s: an enum needs values", pname)
			}
			for _, v := range p.Values {
				if !safeRe.MatchString(v) && !(a.Class == ClassRead && readSafeRe.MatchString(v)) {
					bad("parameter %s value %q: no wildcard, separator, space or quote", pname, v)
				}
			}
		case "pattern":
			if priv {
				bad("parameter %s: a pattern never reaches a privileged command", pname)
			}
			if _, err := regexp.Compile("^(?:" + p.Pattern + ")$"); err != nil || p.Pattern == "" {
				bad("parameter %s: a pattern that compiles", pname)
			}
		default:
			bad("parameter %s: kind is this_host, enum or pattern", pname)
		}
		if p.Kind != "this_host" && !used[pname] {
			bad("parameter %s is declared but not used in argv", pname)
		}
	}
	if a.PerHour < 1 {
		bad("per_hour must be at least 1")
	}
	if a.Timeout <= 0 {
		bad("timeout must be > 0")
	}
	for _, p := range a.Pre {
		args, ok := PreKinds[p.Kind]
		if !ok {
			bad("precondition kind %q is not one the agent can check", p.Kind)
			continue
		}
		if len(p.Args) != len(args) {
			bad("precondition %s takes %v", p.Kind, args)
		}
		for _, k := range args {
			if p.Args[k] == "" {
				bad("precondition %s needs %s", p.Kind, k)
			}
		}
		// The disk kinds' values are checked at load, as the agent checks them again before it reads.
		switch p.Kind {
		case "disk_free_ratio_below":
			if _, _, err := DiskRatioArgs(p.Args); err != nil {
				bad("precondition %s: %v", p.Kind, err)
			}
		case "path_exists":
			if _, err := PathArg(p.Args["path"]); err != nil {
				bad("precondition %s: %v", p.Kind, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Keys are the accepted execution-signing keys, by id.
func (c *Config) Keys() map[string]ed25519.PublicKey { return c.keys }

// Argv resolves an action's argv for an execution's parameters, checking each against its declaration;
// it is the only way the agent builds a command. The execution must name exactly the declared parameters.
func (c *Config) Argv(action string, params map[string]string) ([]string, error) {
	a, ok := c.Actions[action]
	if !ok {
		return nil, fmt.Errorf("%s is not allowed on this host", action)
	}
	for name := range params {
		if _, ok := a.Params[name]; !ok {
			return nil, fmt.Errorf("parameter %s is not declared for %s", name, action)
		}
	}
	for name, p := range a.Params {
		v, ok := params[name]
		if !ok {
			return nil, fmt.Errorf("parameter %s is missing", name)
		}
		switch p.Kind {
		case "this_host":
			if v != c.Host {
				return nil, fmt.Errorf("parameter %s=%q: this is %s", name, v, c.Host)
			}
		case "enum":
			if !contains(p.Values, v) {
				return nil, fmt.Errorf("parameter %s=%q is not one of %v", name, v, p.Values)
			}
		case "pattern":
			if !regexp.MustCompile("^(?:" + p.Pattern + ")$").MatchString(v) {
				return nil, fmt.Errorf("parameter %s=%q does not match", name, v)
			}
		}
	}
	out := make([]string, len(a.Argv))
	for i, el := range a.Argv {
		if m := placeRe.FindStringSubmatch(el); m != nil {
			out[i] = params[m[1]]
		} else {
			out[i] = el
		}
	}
	return out, nil
}

// Sudoers writes the lines the agent's user needs: one per privileged action and combination of enum
// values (capped), absolute paths, no wildcard (validation refused any). Check the result with
// `visudo -c -f` before installing it.
func (c *Config) Sudoers() (string, error) {
	var lines []string
	names := make([]string, 0, len(c.Actions))
	for n := range c.Actions {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		a := c.Actions[name]
		if !a.Privileged() {
			continue
		}
		runAs, cmd := "root", a.Argv[2:]
		if len(cmd) >= 2 && cmd[0] == "-u" {
			runAs, cmd = cmd[1], cmd[2:]
		}
		combos := [][]string{{}}
		for _, el := range cmd {
			vals := []string{el}
			if m := placeRe.FindStringSubmatch(el); m != nil {
				vals = a.Params[m[1]].Values
			}
			var next [][]string
			for _, cmb := range combos {
				for _, v := range vals {
					next = append(next, append(append([]string{}, cmb...), v))
				}
			}
			combos = next
			if len(combos) > 64 {
				return "", fmt.Errorf("action %s: more than 64 sudoers lines", name)
			}
		}
		for _, cmb := range combos {
			if len(cmb) == 1 {
				// a command alone in sudoers allows it with ANY arguments; "" allows none
				cmb = append(cmb, `""`)
			}
			lines = append(lines, fmt.Sprintf("%s ALL=(%s) NOPASSWD: %s  # %s", c.User, runAs, strings.Join(cmb, " "), name))
		}
	}
	var b strings.Builder
	b.WriteString("# Generated by flotilla-host from this host's config (ADR-0006 §5). Do not edit: change the config\n")
	b.WriteString("# by a reviewed deploy and generate again. Check with visudo -c -f before installing.\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	return b.String(), nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

var binPathRe = regexp.MustCompile(`^/[A-Za-z0-9/_.-]+$`)

// UpdaterSudoers is the line every host's sudoers carries beside its actions' (ADR-0006 §9, amended 2026-12-03): the
// agent's user may run the installed binary's updater as root, with exactly that one argument. The updater installs only
// a build the release key signed, so the line gives the agent no command of its choosing.
func (c *Config) UpdaterSudoers(bin string) (string, error) {
	if !binPathRe.MatchString(bin) {
		return "", fmt.Errorf("the agent's binary %q is not an absolute path sudoers can hold", bin)
	}
	return fmt.Sprintf("%s ALL=(root) NOPASSWD: %s update  # the self-update\n", c.User, bin), nil
}
