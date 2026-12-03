package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/chipi/flotilla/internal/release"
)

func TestSignWritesAManifestTheUpdaterAccepts(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	d := t.TempDir()
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	kf := filepath.Join(d, "key")
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	bin := filepath.Join(d, "flotilla-host-darwin-arm64")
	os.WriteFile(bin, []byte("a build"), 0o755)
	if err := sign(kf, "sha-abcdef1", 1700000000, []string{bin}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(bin + ".manifest")
	sig, _ := os.ReadFile(bin + ".sig")
	m, err := release.Verify(pub, body, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Accept([]byte("a build"), "darwin", "arm64", 1699999999); err != nil {
		t.Error(err)
	}
	if err := sign(kf, "sha-abcdef1", 0, []string{bin}); err == nil {
		t.Error("a build with no signing time was signed")
	}
	other := filepath.Join(d, "flotillad")
	os.WriteFile(other, []byte("x"), 0o755)
	if err := sign(kf, "sha-abcdef1", 1, []string{other}); err == nil {
		t.Error("a binary not named for its platform was signed")
	}
}
