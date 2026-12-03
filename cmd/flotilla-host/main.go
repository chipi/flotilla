// flotilla-host — the host agent (ADR-0006, ADR-0009): runs on a host as its own unprivileged user,
// dials flotillad, and runs only what this host's own config allows.
//
//	flotilla-host enrol   [flags] < token   once, at install: makes the key here, gets the certificate
//	flotilla-host run     [flags]           the service
//	flotilla-host sudoers -config FILE       the sudoers lines for this host's privileged actions, and the updater's
//	flotilla-host update                     as root, by the agent's sudoers line: installs the staged signed build (ADR-0006 §9)
//	flotilla-host link    [flags]           a remote worker's link (RFC-0011): -identity, -worker,
//	                                        -worker-url, -worker-token-file; enrol with -identity first
//
// Flags: -config (the host's config, root-owned), -state (the key, the certificate and the executions
// store), -audit (the audit log, in a root-owned directory), -addr (flotillad's host endpoint), -server-name
// (its name in flotillad's certificate), -root (the root CA's certificate, pinned). The enrolment token
// comes on stdin only: never a flag, never the environment.
package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chipi/flotilla/internal/hostagent"
	"github.com/chipi/flotilla/internal/hostaudit"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostcfg"
	"github.com/chipi/flotilla/internal/hostexec"
	"github.com/chipi/flotilla/internal/hostupdate"
	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/release"
	"github.com/chipi/flotilla/internal/slackconn"
	"github.com/chipi/flotilla/internal/worker"
)

// set at build time: -ldflags "-X main.version=sha-<7> -X main.built=<unix seconds, CI's signing time>"; releaseKey
// only by the e2e's build, which signs with its own key (a test pins the image's to release.Key)
var version = "dev"

var (
	built      = "0"
	releaseKey = release.Key
)

// BinPath is where the install puts the binary (deploy/host/remote-install.sh): the updater replaces it.
const BinPath = "/usr/local/libexec/flotilla-host/flotilla-host"

// followFile, in a link's state, holds flotillad's version after a refusal for the link's (deploy/remote/follow.sh reads it)
// when the link has no -follow directory.
const followFile = "flotillad-version"

type opts struct {
	config, state, audit, addr, serverName, root string
	heartbeat                                    time.Duration
	// a remote worker's link (RFC-0011)
	identity, worker, workerURL, workerToken, follow string
	bin                                              string
}

// followPath is where a link writes flotillad's version: <identity>.version in the machine's shared -follow directory,
// which flotilla-remote-follow.path watches; a systemd path unit cannot watch a file under each link's own state.
func (o opts) followPath() string {
	if o.follow != "" {
		return filepath.Join(o.follow, o.identity+".version")
	}
	return filepath.Join(o.state, followFile)
}

// writeFollow replaces the file whole, by rename, so follow.sh never reads half a version.
func writeFollow(path, v string) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(v+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: flotilla-host enrol|run|sudoers [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var o opts
	fs.StringVar(&o.config, "config", "/etc/flotilla-host/config.json", "this host's config")
	fs.StringVar(&o.state, "state", hostcfg.DefaultAgentPaths.State, "the key, the certificate and the executions store")
	fs.StringVar(&o.audit, "audit", hostcfg.DefaultAgentPaths.Audit, "the audit log")
	fs.StringVar(&o.addr, "addr", "", "flotillad's host endpoint, host:port")
	fs.StringVar(&o.serverName, "server-name", "", "flotillad's name in its certificate")
	fs.StringVar(&o.root, "root", "/etc/flotilla-host/root.crt", "the root CA's certificate")
	fs.DurationVar(&o.heartbeat, "heartbeat", 30*time.Second, "the heartbeat interval (flotillad's hosts.heartbeat must match)")
	fs.StringVar(&o.identity, "identity", "", "a remote worker's identity, w-<worker>-<node> (link, and enrol for a link)")
	fs.StringVar(&o.worker, "worker", "", "the worker the link serves, as flotillad.yaml names it")
	fs.StringVar(&o.workerURL, "worker-url", "", "the worker's own API beside the link, http://...:8081")
	fs.StringVar(&o.workerToken, "worker-token-file", "", "the worker's token file")
	fs.StringVar(&o.follow, "follow", "", "the machine's shared directory a link writes flotillad's version to (deploy/remote/follow.sh)")
	fs.StringVar(&o.bin, "bin", BinPath, "the installed binary (sudoers, update)")
	fs.Parse(os.Args[2:])
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", "flotilla-host", "version", version)
	var err error
	switch cmd {
	case "enrol":
		err = enrol(o, os.Stdin)
	case "run":
		err = run(o, log)
	case "link":
		err = link(o, log)
	case "sudoers":
		var cfg *hostcfg.Config
		if cfg, err = hostcfg.LoadWith(o.config, o.agentPaths()); err == nil {
			var s, u string
			if s, err = cfg.Sudoers(); err == nil {
				if u, err = cfg.UpdaterSudoers(o.bin); err == nil {
					fmt.Print(s + u)
				}
			}
		}
	case "update":
		err = update(o)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "flotilla-host:", err)
		os.Exit(1)
	}
}

func (o opts) need() error {
	if o.addr == "" || o.serverName == "" {
		return errors.New("-addr and -server-name are required")
	}
	return nil
}

// agentPaths are the agent's own files as its flags place them: no read opens any of them.
func (o opts) agentPaths() hostcfg.AgentPaths {
	return hostcfg.AgentPaths{State: o.state, Audit: o.audit, Key: keyPath(o.state)}
}

func keyPath(state string) string   { return filepath.Join(state, "key.pem") }
func chainPath(state string) string { return filepath.Join(state, "cert.pem") }

// loadKey reads this host's key, or with create makes one (mode 600, never overwritten).
func loadKey(state string, create bool) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(keyPath(state))
	if err == nil {
		return hostca.ParseKey(b)
	}
	if !errors.Is(err, os.ErrNotExist) || !create {
		return nil, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pemKey, err := hostca.KeyPEM(key)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(keyPath(state), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(pemKey); err != nil {
		f.Close()
		return nil, err
	}
	return key, f.Close()
}

// saveChain replaces the certificate file whole (a renewal must never leave half a file).
func saveChain(state string, b []byte) error {
	tmp := chainPath(state) + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, chainPath(state))
}

func enrol(o opts, stdin *os.File) error {
	if err := o.need(); err != nil {
		return err
	}
	name := o.identity // a link enrols under its worker identity, with no host config
	if name == "" {
		cfg, err := hostcfg.LoadWith(o.config, o.agentPaths())
		if err != nil {
			return err
		}
		name = cfg.Host
	}
	root, err := readRoot(o.root)
	if err != nil {
		return err
	}
	tok, _ := bufio.NewReader(stdin).ReadString('\n')
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return errors.New("the enrolment token comes on stdin")
	}
	if err := os.MkdirAll(o.state, 0o700); err != nil {
		return err
	}
	key, err := loadKey(o.state, true)
	if err != nil {
		return err
	}
	chain, err := hostagent.Enrol(context.Background(), o.addr, o.serverName, root, name, tok, key)
	if err != nil {
		return err
	}
	if err := saveChain(o.state, chain); err != nil {
		return err
	}
	fmt.Printf("enrolled %s with %s\n", name, o.addr)
	return nil
}

// link runs a remote worker's link: it holds the worker identity's key and certificate in -state, and
// the worker's token in -worker-token-file (the worker's own), and nothing else of the host.
func link(o opts, log *slog.Logger) error {
	if err := o.need(); err != nil {
		return err
	}
	if o.identity == "" || o.worker == "" || o.workerURL == "" || o.workerToken == "" {
		return errors.New("link needs -identity, -worker, -worker-url and -worker-token-file")
	}
	root, err := readRoot(o.root)
	if err != nil {
		return err
	}
	key, err := loadKey(o.state, false)
	if err != nil {
		return fmt.Errorf("the link's key (enrol with -identity first): %w", err)
	}
	tok, err := readToken(o.workerToken, "")
	if err != nil {
		return err
	}
	followed := ""
	l := &hostagent.Link{Addr: o.addr, ServerName: o.serverName, Root: root, Identity: o.identity, Worker: o.worker,
		Version: version, Key: key, Heartbeat: o.heartbeat, Log: log.With("role", "worker link", "worker", o.worker),
		LoadChain: func() ([]byte, error) { return os.ReadFile(chainPath(o.state)) },
		SaveChain: func(b []byte) error { return saveChain(o.state, b) },
		Local:     worker.New(o.workerURL, tok),
		// flotillad's version, for the machine's remote stack to follow (deploy/remote/follow.sh): written whole, by
		// rename, once per version a process is refused for, so a link that keeps retrying does not keep triggering it
		OnVersionRefused: func(v string) {
			if v == followed {
				return
			}
			followed = v
			if err := writeFollow(o.followPath(), v); err != nil {
				log.Warn("flotillad's version not written for the stack to follow", "version", v, "err", err)
				return
			}
			log.Info("flotillad's version written for the stack to follow", "version", v, "path", o.followPath())
		}}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("worker link starting", "identity", o.identity, "worker", o.worker, "addr", o.addr)
	if err := l.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func readRoot(path string) (*x509.Certificate, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return hostca.ParseCert(b)
}

func run(o opts, log *slog.Logger) error {
	if err := o.need(); err != nil {
		return err
	}
	// the agent's own lines also go to flotillad while connected (the file stays the full record)
	fw := hostagent.NewForwarder(log.Handler())
	log = slog.New(fw)
	cfg, err := hostcfg.LoadWith(o.config, o.agentPaths())
	if err != nil {
		return err
	}
	root, err := readRoot(o.root)
	if err != nil {
		return err
	}
	key, err := loadKey(o.state, false)
	if err != nil {
		return fmt.Errorf("this host's key (enrol first): %w", err)
	}
	db, n, err := hostexec.Open(filepath.Join(o.state, "executions.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	if n > 0 {
		log.Warn("executions left started by the last run are unknown now", "count", n)
	}
	audit, err := hostaudit.Open(o.audit)
	if err != nil {
		return err
	}
	defer audit.Close()
	x := hostexec.New(db, audit, cfg, hostexec.ExecRunner{}, hostexec.LocalChecker{Run: hostexec.ExecRunner{}})
	if cfg.ReadCeiling == "auto" {
		// a read is the only thing that runs unapproved, so it never runs with a root-equivalent user's reach
		// asked again before every read, so a group added after start counts at the next one
		x.ReadsGuard = func() string { return hostexec.ReadsBlockedReason(cfg.User) }
		if why := x.ReadsGuard(); why != "" {
			log.Warn("reads refused: "+why, "read_ceiling", cfg.ReadCeiling)
		}
	}
	a := &hostagent.Agent{Addr: o.addr, ServerName: o.serverName, Root: root, Host: cfg.Host, Version: version, Key: key,
		LoadChain: func() ([]byte, error) { return os.ReadFile(chainPath(o.state)) },
		SaveChain: func(b []byte) error { return saveChain(o.state, b) },
		Exec:      x, Heartbeat: o.heartbeat, Log: log, Forward: fw, Ceiling: cfg.Ceiling, Allowlist: allowlist(cfg), ReadCeiling: cfg.ReadCeiling,
		Stage: stager(o), Apply: applyUpdate(o)}
	if sc := cfg.Slack; sc != nil {
		bot, err := readToken(sc.BotTokenFile, "xoxb-")
		if err != nil {
			return err
		}
		app, err := readToken(sc.AppTokenFile, "xapp-")
		if err != nil {
			return err
		}
		a.Slack = slackconn.New(bot, app, sc.Channel, log.With("role", "slack connector"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("flotilla-host starting", "host", cfg.Host, "addr", o.addr, "ceiling", cfg.Ceiling, "read_ceiling", cfg.ReadCeiling, "actions", len(cfg.Actions))
	err = a.Run(ctx)
	if errors.Is(err, hostagent.ErrUpdated) {
		// the service manager starts the new build (systemd Restart=always, launchd KeepAlive)
		log.Info("flotilla-host stopped for its update")
		return nil
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	log.Info("flotilla-host stopped")
	return nil
}

// allowlist is this host's config as hello reports it (G10), in a stable order.
func allowlist(cfg *hostcfg.Config) []hostwire.AllowedAction {
	names := make([]string, 0, len(cfg.Actions))
	for n := range cfg.Actions {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]hostwire.AllowedAction, 0, len(names))
	for _, n := range names {
		a := cfg.Actions[n]
		out = append(out, hostwire.AllowedAction{Name: n, Argv: a.Argv, PerHour: a.PerHour, Timeout: time.Duration(a.Timeout).String(), Class: a.Class})
	}
	return out
}

// readToken reads a Slack token from a file only the agent's user may read (mode 600 or stricter).
func readToken(path, prefix string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("token: %s is mode %o: a token file is readable by its owner only (600)", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(tok, prefix) || strings.ContainsAny(tok, " \n\t") {
		return "", fmt.Errorf("token: %s does not hold one %s… token", path, prefix)
	}
	return tok, nil
}

func builtAt() int64 {
	n, _ := strconv.ParseInt(built, 10, 64)
	return n
}

// stager is the agent's side of the self-update; nil when this build pins no key it can read.
func stager(o opts) *hostupdate.Stager {
	k, err := release.ParseKey(releaseKey)
	if err != nil {
		return nil
	}
	return &hostupdate.Stager{State: o.state, Key: k, Version: version, Built: builtAt(), OS: runtime.GOOS, Arch: runtime.GOARCH}
}

// applyUpdate runs the updater as root through the agent's one sudoers line for it: exactly `BIN update`, no flags.
func applyUpdate(o opts) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, hostcfg.Sudo, "-n", o.bin, "update").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// update is the root side: it installs the staged build when the pinned release key signed it, then writes the sudoers
// lines the new build generates (checked with visudo first; the old ones stay when they do not check). It takes no flags
// under sudo, so every path is the install's.
func update(o opts) error {
	if os.Geteuid() != 0 {
		return errors.New("update runs as root, through the agent's sudoers line")
	}
	k, err := release.ParseKey(releaseKey)
	if err != nil {
		return fmt.Errorf("the pinned release key: %w", err)
	}
	u := &hostupdate.Updater{State: o.state, Bin: o.bin, Key: k, Built: builtAt(), OS: runtime.GOOS, Arch: runtime.GOARCH}
	v, err := u.Apply()
	if errors.Is(err, hostupdate.ErrNothing) {
		fmt.Println("nothing staged")
		return nil
	}
	if err != nil {
		return fmt.Errorf("the staged build refused: %w", err)
	}
	fmt.Printf("installed %s\n", v)
	if err := putSudoers(o); err != nil {
		return fmt.Errorf("installed %s, but its sudoers lines did not go in (the old ones stay): %w", v, err)
	}
	return nil
}

const sudoersFile = "/etc/sudoers.d/flotilla-host"

func putSudoers(o opts) error {
	lines, err := exec.Command(o.bin, "sudoers", "-config", o.config, "-bin", o.bin).Output()
	if err != nil {
		return fmt.Errorf("the new build's sudoers: %w", err)
	}
	// a name with a dot: sudo's includedir skips it until it is renamed into place
	tmp := sudoersFile + ".new"
	if err := os.WriteFile(tmp, lines, 0o440); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if out, err := exec.Command("/usr/sbin/visudo", "-cf", tmp).CombinedOutput(); err != nil {
		return fmt.Errorf("visudo refused them: %s", strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmp, 0o440); err != nil {
		return err
	}
	return os.Rename(tmp, sudoersFile)
}
