// Package release is ADR-0006 §9's signed releases of the host agent: CI signs a manifest for each binary with a
// key only its secret store holds, and the host's updater, running as root, installs a binary only under a manifest
// the pinned key signed, for its own platform, built after itself.
package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
)

// domain is signed before the manifest, so a signature made for anything else never verifies as a release.
const domain = "flotilla-release-v1\n"

type Manifest struct {
	Version string `json:"version"` // sha-<7>
	Built   int64  `json:"built"`   // the commit's time, unix seconds: what orders releases
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"` // of the binary, hex
}

// Sign returns the manifest's exact bytes and the signature over them.
func Sign(key ed25519.PrivateKey, m Manifest) (body, sig []byte, err error) {
	if err := m.valid(); err != nil {
		return nil, nil, err
	}
	if body, err = json.Marshal(m); err != nil {
		return nil, nil, err
	}
	return body, ed25519.Sign(key, append([]byte(domain), body...)), nil
}

// Verify checks the signature over body with pub and returns the manifest it holds.
func Verify(pub ed25519.PublicKey, body, sig []byte) (Manifest, error) {
	var m Manifest
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, append([]byte(domain), body...), sig) {
		return m, errors.New("the manifest's signature does not verify with the release key")
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, fmt.Errorf("the manifest: %w", err)
	}
	return m, m.valid()
}

func (m Manifest) valid() error {
	if m.Version == "" || m.Built <= 0 || m.OS == "" || m.Arch == "" || len(m.SHA256) != 64 {
		return errors.New("the manifest lacks a version, built time, platform or sha256")
	}
	return nil
}

// Accept reports why a verified manifest may not replace the running binary (built at built, for os and arch), or
// nil: it must be for this platform, built after the running binary, and describe exactly bin.
func (m Manifest) Accept(bin []byte, os, arch string, built int64) error {
	switch sum := sha256.Sum256(bin); {
	case m.OS != os || m.Arch != arch:
		return fmt.Errorf("the release is for %s/%s, this host is %s/%s", m.OS, m.Arch, os, arch)
	case m.Built <= built:
		return fmt.Errorf("the release %s (built %d) is not newer than this agent (built %d)", m.Version, m.Built, built)
	case hex.EncodeToString(sum[:]) != m.SHA256:
		return errors.New("the binary's sha256 is not the manifest's")
	}
	return nil
}

// ParsePrivateKey reads a PKCS#8 PEM Ed25519 key (openssl genpkey -algorithm ed25519).
func ParsePrivateKey(b []byte) (ed25519.PrivateKey, error) {
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("no PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(p.Bytes)
	if err != nil {
		return nil, err
	}
	if e, ok := k.(ed25519.PrivateKey); ok {
		return e, nil
	}
	return nil, errors.New("not an Ed25519 key")
}

// ParsePublicKey reads a PKIX PEM Ed25519 public key (openssl pkey -pubout).
func ParsePublicKey(b []byte) (ed25519.PublicKey, error) {
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("no PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(p.Bytes)
	if err != nil {
		return nil, err
	}
	if e, ok := k.(ed25519.PublicKey); ok {
		return e, nil
	}
	return nil, errors.New("not an Ed25519 key")
}

// Key is the release public key the agent pins (ADR-0006 §9): the base64 of its DER (`openssl pkey -pubout`, the line
// between the PEM armour). Its private half is only in CI's secret store (FLOTILLA_RELEASE_KEY).
const Key = "MCowBQYDK2VwAyEA8xa3sPvn2tsRfzlk+B2teYfjKMO1Y4jmdq+56LRQ/Xg=" // gitleaks:allow (the public half: SPKI, not a secret)

// ParseKey reads a public key in Key's form.
func ParseKey(b64 string) (ed25519.PublicKey, error) {
	return ParsePublicKey([]byte("-----BEGIN PUBLIC KEY-----\n" + b64 + "\n-----END PUBLIC KEY-----\n"))
}
