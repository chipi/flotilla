package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chipi/flotilla/internal/api"
	"github.com/chipi/flotilla/internal/hostalert"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostcheck"
	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/store"
	"github.com/chipi/flotilla/internal/telemetry"
)

// HostsConfig is the host agents' endpoint (ADR-0006 §2, decided 1): its own port with mutual TLS,
// reached however the installation chooses (this installation: its tailnet, a TCP passthrough).
type HostsConfig struct {
	Listen string `yaml:"listen"`
	// intermediate.crt, intermediate.key and root.crt, from `flotilla ca intermediate` (the root's key
	// never comes here)
	CADir string `yaml:"ca_dir"`
	// the names agents dial flotillad by; its server certificate carries them
	ServerNames []string `yaml:"server_names"`
	// the agents' heartbeat interval (their -heartbeat); silent for three, a connection is dropped.
	// Unset: 30s.
	Heartbeat time.Duration `yaml:"heartbeat"`
	// Optional: the execution-signing key (`flotilla ca signing-key`) and its id, which each host's config
	// lists among its accepted keys. Unset: flotillad sends no execution.
	SigningKeyFile string `yaml:"signing_key_file"`
	SigningKeyID   string `yaml:"signing_key_id"`
}

var keyIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func (h HostsConfig) validate() error {
	if h.Listen == "" {
		return nil
	}
	if h.CADir == "" || len(h.ServerNames) == 0 {
		return errors.New("hosts: listen needs ca_dir and server_names")
	}
	if h.Heartbeat < 0 {
		return errors.New("hosts: heartbeat cannot be negative")
	}
	if (h.SigningKeyFile == "") != (h.SigningKeyID == "") {
		return errors.New("hosts: signing_key_file and signing_key_id go together")
	}
	if h.SigningKeyID != "" && !keyIDRe.MatchString(h.SigningKeyID) {
		return fmt.Errorf("hosts: signing_key_id %q", h.SigningKeyID)
	}
	return nil
}

// loadSigningKey reads the execution-signing key (a PEM PKCS #8 Ed25519 key, mode 600).
func loadSigningKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return hostca.ParseKey(b)
}

// loadHostCA reads the intermediate and the root, and refuses an intermediate the root did not sign.
func loadHostCA(dir string) (*hostca.CA, *x509.Certificate, error) {
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) }
	certPEM, err := read("intermediate.crt")
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := read("intermediate.key")
	if err != nil {
		return nil, nil, err
	}
	rootPEM, err := read("root.crt")
	if err != nil {
		return nil, nil, err
	}
	inter, err := hostca.Load(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("the intermediate: %w", err)
	}
	root, err := hostca.ParseCert(rootPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("the root: %w", err)
	}
	if err := inter.Cert.CheckSignatureFrom(root); err != nil {
		return nil, nil, fmt.Errorf("the intermediate is not the root's: %w", err)
	}
	return inter, root, nil
}

// watchHosts logs a host alert once when it starts (an ERROR, which reaches GlitchTip) and once when it
// clears (ADR-0006 §10). A host in limits.Intermittent (flotillad.yaml: a remote worker with intermittent: true, or hosts_intermittent) never alerts for not_connected.
func watchHosts(ctx context.Context, st *store.Store, w *hostalert.Watcher, now time.Time, limits hostalert.Limits, log *slog.Logger) {
	hs, err := st.Hosts(ctx)
	if err != nil {
		log.Error("host alerts: the store", "err", err)
		return
	}
	started, cleared := w.Update(hostalert.Check(hs, now, limits))
	for _, a := range started {
		log.Error("host alert", "host", a.Host, "kind", a.Kind, "detail", a.Detail)
	}
	for _, a := range cleared {
		log.Info("host alert cleared", "host", a.Host, "kind", a.Kind)
	}
}

// recordContact keeps what the endpoint heard from a host in the store.
func recordContact(st *store.Store, log *slog.Logger) func(hostlink.HostState) {
	return func(h hostlink.HostState) {
		if err := st.RecordHostContact(context.Background(), store.HostContact{Host: h.Host, Connected: h.Connected, Version: h.Version,
			ConnectedAt: h.ConnectedAt, LastContact: h.LastContact, ClockOffset: h.ClockOffset, ChainHead: h.ChainHead,
			Ceiling: h.Ceiling, Allowlist: allowlistJSON(h), ReadCeiling: h.ReadCeiling}); err != nil {
			log.Error("host contact: the store", "host", h.Host, "err", err)
		}
	}
}

// serverCert is flotillad's certificate for the endpoint: a key made in memory at start, issued by the
// intermediate, and issued again when less than renewServer is left (flotillad may run longer than one
// certificate lasts).
type serverCert struct {
	ca    *hostca.CA
	names []string
	now   func() time.Time

	mu  sync.Mutex
	cur *tls.Certificate
}

const renewServer = 30 * 24 * time.Hour

func (s *serverCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.Leaf.NotAfter.Sub(s.now()) > renewServer {
		return s.cur, nil
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	c, err := s.ca.IssueServer(pub, s.names, s.now())
	if err != nil {
		return nil, err
	}
	s.cur = &tls.Certificate{Certificate: [][]byte{c.Raw, s.ca.Cert.Raw}, PrivateKey: key, Leaf: c}
	return s.cur, nil
}

// allowlistJSON is the host's reported allowlist as the store keeps it ("" when the agent sent none).
func allowlistJSON(h hostlink.HostState) string {
	if len(h.Allowlist) == 0 {
		return ""
	}
	b, err := json.Marshal(h.Allowlist)
	if err != nil {
		return ""
	}
	return string(b)
}

// validateHostRead checks the host check's keys and sets their defaults.
func (c *Config) validateHostRead() []error {
	var errs []error
	if c.HostReadWithin < 0 || c.HostReadInterval < 0 || c.HostOfflineMax < 0 {
		errs = append(errs, errors.New("host_read_interval, host_read_within and host_offline_max: a positive duration, or unset for the default (1h, 24h, 7d)"))
	}
	if c.HostReadWithin == 0 {
		c.HostReadWithin = hostcheck.DefaultReadWithin
	}
	if c.HostReadInterval == 0 {
		c.HostReadInterval = time.Hour
	}
	if c.HostOfflineMax == 0 {
		c.HostOfflineMax = hostcheck.DefaultOfflineMax
	}
	if c.HostReadInterval > c.HostReadWithin {
		errs = append(errs, fmt.Errorf("host_read_interval %s is over host_read_within %s: a host would be read too seldom to ever pass", c.HostReadInterval, c.HostReadWithin))
	}
	for _, n := range c.HostsIntermittent {
		if n == "" || hostca.WorkerIdentityRe.MatchString(n) {
			errs = append(errs, fmt.Errorf("hosts_intermittent %q: a host agent's name (a remote worker's link is marked intermittent: true on the worker)", n))
		}
	}
	return errs
}

// signedPlatforms are the os/arch pairs the image carries a signed host agent build for (ADR-0006 §9): a build counts with its signature.
func signedPlatforms(dir string) []string {
	sigs, _ := filepath.Glob(filepath.Join(dir, "flotilla-host-*.sig"))
	out := make([]string, 0, len(sigs))
	for _, s := range sigs {
		p := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(s), "flotilla-host-"), ".sig")
		out = append(out, strings.Replace(p, "-", "/", 1))
	}
	sort.Strings(out)
	return out
}

// signedBuildsLine is -check's line about the signed agent builds; deploy.sh refuses an image that says it has none, since the agents of
// the installation's hosts update themselves from these and an image without them would leave them at the old version for good.
func signedBuildsLine(dir string) string {
	ps := signedPlatforms(dir)
	if len(ps) == 0 {
		return "host agent builds: no signed agent builds (this image cannot update a host agent)"
	}
	return "host agent builds: signed for " + strings.Join(ps, ", ")
}

// hostLimits are the alert watch's limits: the defaults, the hosts that never alert for not_connected, and what version_behind needs.
// A dev build has no version to hold agents to.
func hostLimits(intermittent map[string]bool, version, releases string, started time.Time) hostalert.Limits {
	l := hostalert.Defaults
	l.Intermittent = intermittent
	if version != "dev" {
		l.Version = version
	}
	l.SignedBuilds = len(signedPlatforms(releases)) > 0
	l.Started = started
	return l
}

// hostCheckSamples is the host check as flotilla_host_check's samples: 1 pass, 0 fail, -1 unknown, per layer and overall ("all").
func hostCheckSamples(rs []hostcheck.Result) []telemetry.Series {
	val := func(v hostcheck.Verdict) float64 {
		switch v {
		case hostcheck.Pass:
			return 1
		case hostcheck.Fail:
			return 0
		}
		return -1
	}
	var out []telemetry.Series
	for _, r := range rs {
		out = append(out, telemetry.Series{Labels: map[string]string{"host": r.Host, "layer": "all"}, V: val(r.Verdict)})
		for _, l := range r.Layers {
			out = append(out, telemetry.Series{Labels: map[string]string{"host": r.Host, "layer": l.Name}, V: val(l.Verdict)})
		}
	}
	return out
}

// pushHostChecks pushes flotilla_host_check every five minutes, from the code the API's host check runs (revoked and unenrolled hosts and
// worker links are not in it).
func pushHostChecks(ctx context.Context, push *telemetry.Pusher, a *api.Server, log *slog.Logger) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		if rs, err := a.HostCheckResults(ctx, ""); err != nil {
			log.Error("host check metric", "err", err)
		} else {
			push.HostChecks(hostCheckSamples(rs))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runScheduledReads runs api.ScheduledReads every minute, and at once when a host connects (kick), so a laptop that wakes is read promptly.
func runScheduledReads(ctx context.Context, a *api.Server, sc *api.ReadSchedule, kick <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		a.ScheduledReads(ctx, sc)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}
	}
}
