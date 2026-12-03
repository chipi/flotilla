package release

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"strings"
	"testing"
)

func manifest(bin []byte) Manifest {
	s := sha256.Sum256(bin)
	return Manifest{Version: "sha-1234567", Built: 2000, OS: "linux", Arch: "amd64", SHA256: hex.EncodeToString(s[:])}
}

func TestASignedReleaseIsAcceptedOnlyForItsPlatformNewerAndExact(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	bin := []byte("the binary")
	body, sig, err := Sign(key, manifest(bin))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Verify(pub, body, sig)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Accept(bin, "linux", "amd64", 1999); err != nil {
		t.Fatalf("a newer release for this platform: %v", err)
	}
	for _, c := range []struct {
		name, os, arch string
		built          int64
		bin            []byte
		want           string
	}{
		{"other platform", "darwin", "amd64", 1999, bin, "this host is darwin/amd64"},
		{"same build", "linux", "amd64", 2000, bin, "not newer"},
		{"older (a rollback)", "linux", "amd64", 2001, bin, "not newer"},
		{"another binary", "linux", "amd64", 1999, []byte("swapped"), "sha256"},
	} {
		if err := m.Accept(c.bin, c.os, c.arch, c.built); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestAManifestNotSignedByThePinnedKeyIsRefused(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	other, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	body, sig, _ := Sign(key, manifest([]byte("b")))
	if _, err := Verify(other, body, sig); err == nil {
		t.Error("another key's verify passed")
	}
	tampered := []byte(strings.Replace(string(body), "2000", "9000", 1))
	if _, err := Verify(pub, tampered, sig); err == nil {
		t.Error("a changed manifest verified")
	}
	// a bare signature over the manifest (without the release domain) is not a release signature
	if _, err := Verify(pub, body, ed25519.Sign(key, body)); err == nil {
		t.Error("a signature without the domain verified")
	}
	_, osig, _ := Sign(otherKey, manifest([]byte("b")))
	if _, err := Verify(pub, body, osig); err == nil || len(other) == 0 {
		t.Error("another key's signature verified")
	}
	if _, err := Verify(pub, []byte(`{"version":"x"}`), ed25519.Sign(key, []byte(domain+`{"version":"x"}`))); err == nil {
		t.Error("an incomplete manifest verified")
	}
	extra := []byte(`{"version":"sha-1","built":1,"os":"linux","arch":"amd64","sha256":"` + strings.Repeat("0", 64) + `","x":1}`)
	if _, err := Verify(pub, extra, ed25519.Sign(key, append([]byte(domain), extra...))); err == nil {
		t.Error("a manifest with an unknown field verified")
	}
}

func TestKeysParseFromOpensslPEM(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	pd, _ := x509.MarshalPKIXPublicKey(pub)
	k, err := ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
	if err != nil || !k.Equal(key) {
		t.Fatalf("private: %v", err)
	}
	p, err := ParsePublicKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pd}))
	if err != nil || !p.Equal(pub) {
		t.Fatalf("public: %v", err)
	}
	if _, err := ParsePublicKey([]byte("nothing")); err == nil {
		t.Error("no PEM parsed")
	}
}

// The pinned key is the committed one and parses: a build that pins another (the e2e's, by -ldflags) is never the image's.
func TestThePinnedReleaseKeyParses(t *testing.T) {
	k, err := ParseKey(Key)
	if err != nil || len(k) != ed25519.PublicKeySize {
		t.Fatalf("%v", err)
	}
}
