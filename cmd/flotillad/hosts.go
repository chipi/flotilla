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
	"sync"
	"time"

	"github.com/chipi/flotilla/internal/hostalert"
	"github.com/chipi/flotilla/internal/hostca"
	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/store"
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
// clears (ADR-0006 §10). A host in intermittent (flotillad.yaml: a remote worker with intermittent: true) never alerts for not_connected.
func watchHosts(ctx context.Context, st *store.Store, w *hostalert.Watcher, now time.Time, intermittent map[string]bool, log *slog.Logger) {
	hs, err := st.Hosts(ctx)
	if err != nil {
		log.Error("host alerts: the store", "err", err)
		return
	}
	limits := hostalert.Defaults
	limits.Intermittent = intermittent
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
