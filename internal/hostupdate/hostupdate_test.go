package hostupdate

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/release"
)

type rig struct {
	pub   ed25519.PublicKey
	key   ed25519.PrivateKey
	state string
	bin   string
}

func newRig(t *testing.T) *rig {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	d := t.TempDir()
	r := &rig{pub: pub, key: key, state: filepath.Join(d, "state"), bin: filepath.Join(d, "libexec", "flotilla-host")}
	os.MkdirAll(r.state, 0o700)
	os.MkdirAll(filepath.Dir(r.bin), 0o755)
	os.WriteFile(r.bin, []byte("old build"), 0o755)
	return r
}

func (r *rig) signed(t *testing.T, bin []byte, m release.Manifest) (body, sig []byte) {
	s := sha256.Sum256(bin)
	m.SHA256 = hex.EncodeToString(s[:])
	body, sig, err := release.Sign(r.key, m)
	if err != nil {
		t.Fatal(err)
	}
	return body, sig
}

func (r *rig) stager() *Stager {
	return &Stager{State: r.state, Key: r.pub, Version: "sha-0000001", Built: 100, OS: "linux", Arch: "amd64"}
}

func (r *rig) updater() *Updater {
	return &Updater{State: r.state, Bin: r.bin, Key: r.pub, Built: 100, OS: "linux", Arch: "amd64"}
}

// stage sends bin in chunks of n bytes, as flotillad does.
func stage(t *testing.T, s *Stager, body, sig, bin []byte, n int) (bool, error) {
	var done bool
	var err error
	for off := 0; off < len(bin); off += n {
		end := min(off+n, len(bin))
		done, err = s.Chunk(hostwire.UpdateBody{Manifest: body, Sig: sig, Size: int64(len(bin)), Offset: int64(off), Data: bin[off:end]})
		if err != nil {
			return done, err
		}
	}
	return done, err
}

var good = release.Manifest{Version: "sha-abcdef1", Built: 200, OS: "linux", Arch: "amd64"}

func TestASignedBuildIsStagedInChunksThenInstalledByTheUpdater(t *testing.T) {
	r := newRig(t)
	bin := []byte(strings.Repeat("new build ", 1000))
	body, sig := r.signed(t, bin, good)
	s := r.stager()
	if !s.Ask("sha-abcdef1") {
		t.Fatal("a new version not asked for")
	}
	s.Want("sha-abcdef1")
	done, err := stage(t, s, body, sig, bin, 777)
	if err != nil || !done {
		t.Fatalf("staged: %v %v", done, err)
	}
	if s.Ask("sha-abcdef1") {
		t.Error("a staged version asked for again")
	}
	v, err := r.updater().Apply()
	if err != nil || v != "sha-abcdef1" {
		t.Fatalf("apply: %q %v", v, err)
	}
	got, _ := os.ReadFile(r.bin)
	fi, _ := os.Stat(r.bin)
	if string(got) != string(bin) || fi.Mode().Perm() != 0o755 {
		t.Errorf("installed %d bytes, mode %v", len(got), fi.Mode().Perm())
	}
	// the stage is the agent's to clear, once it runs the new build
	if _, err := os.Stat(filepath.Join(r.state, Dir, Ready)); err != nil {
		t.Error("the updater touched the stage")
	}
	next := r.stager()
	next.Version = "sha-abcdef1"
	next.Clean()
	if _, err := os.Stat(filepath.Join(r.state, Dir, Binary)); !os.IsNotExist(err) {
		t.Error("the new build did not clear its stage")
	}
}

func TestTheAgentRefusesABuildBeforeDownloadingIt(t *testing.T) {
	for _, c := range []struct {
		name string
		m    release.Manifest
		want string
	}{
		{"older", release.Manifest{Version: "sha-abcdef1", Built: 50, OS: "linux", Arch: "amd64"}, "not newer"},
		{"other platform", release.Manifest{Version: "sha-abcdef1", Built: 200, OS: "darwin", Arch: "arm64"}, "this host is linux/amd64"},
		{"other version", release.Manifest{Version: "sha-9999999", Built: 200, OS: "linux", Arch: "amd64"}, "asked for sha-abcdef1"},
	} {
		r := newRig(t)
		body, sig := r.signed(t, []byte("b"), c.m)
		s := r.stager()
		s.Want("sha-abcdef1")
		if _, err := stage(t, s, body, sig, []byte("b"), 1); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if s.Ask("sha-abcdef1") {
			t.Errorf("%s: a refused version asked for again", c.name)
		}
	}
	r := newRig(t)
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	body, sig := r.signed(t, []byte("b"), good)
	s := r.stager()
	s.Key = other
	s.Want("sha-abcdef1")
	if _, err := stage(t, s, body, sig, []byte("b"), 1); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("another key: %v", err)
	}
	if done, err := r.stager().Chunk(hostwire.UpdateBody{Manifest: body, Sig: sig, Size: 1, Data: []byte("b")}); done || err != nil {
		t.Errorf("a chunk nobody asked for: %v %v", done, err)
	}
	if (&Stager{State: r.state, Version: "sha-0000001"}).Ask("sha-abcdef1") {
		t.Error("an agent with no pinned key asked")
	}
}

// stageRaw writes a stage as a hostile agent could.
func stageRaw(t *testing.T, r *rig, version string, body, sig, bin []byte) string {
	d := filepath.Join(r.state, Dir)
	os.MkdirAll(d, 0o700)
	os.WriteFile(filepath.Join(d, Manifest), body, 0o600)
	os.WriteFile(filepath.Join(d, Sig), sig, 0o600)
	if bin != nil {
		os.WriteFile(filepath.Join(d, Binary), bin, 0o600)
	}
	os.WriteFile(filepath.Join(d, Ready), []byte(version+"\n"), 0o600)
	return d
}

func TestTheUpdaterInstallsOnlyWhatTheReleaseKeySigned(t *testing.T) {
	bin := []byte("new build")
	check := func(name string, r *rig, want string) {
		t.Helper()
		if _, err := r.updater().Apply(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
		if got, _ := os.ReadFile(r.bin); string(got) != "old build" {
			t.Errorf("%s: the binary was replaced", name)
		}
	}

	r := newRig(t)
	body, sig := r.signed(t, bin, good)
	stageRaw(t, r, "sha-abcdef1", body, sig, []byte("swapped build"))
	check("another binary", r, "sha256")

	r = newRig(t)
	body, sig = r.signed(t, bin, good)
	stageRaw(t, r, "sha-abcdef1", []byte(strings.Replace(string(body), `"built":200`, `"built":900`, 1)), sig, bin)
	check("a changed manifest", r, "signature")

	r = newRig(t)
	body, sig = r.signed(t, bin, release.Manifest{Version: "sha-abcdef1", Built: 100, OS: "linux", Arch: "amd64"})
	stageRaw(t, r, "sha-abcdef1", body, sig, bin)
	check("not newer (a rollback)", r, "not newer")

	r = newRig(t)
	body, sig = r.signed(t, bin, good)
	stageRaw(t, r, "sha-9999999", body, sig, bin)
	check("staged under another version", r, "signed as sha-abcdef1")

	r = newRig(t)
	body, sig = r.signed(t, bin, good)
	d := stageRaw(t, r, "sha-abcdef1", body, sig, nil)
	os.Symlink(r.bin, filepath.Join(d, Binary))
	check("a symlink out of the stage", r, "")

	r = newRig(t)
	body, sig = r.signed(t, bin, good)
	d = stageRaw(t, r, "sha-abcdef1", body, sig, nil)
	if err := syscall.Mkfifo(filepath.Join(d, Binary), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a FIFO", r, "not a regular file")

	r = newRig(t)
	body, sig = r.signed(t, bin, good)
	stageRaw(t, r, "sha-abcdef1", body, sig, bin)
	u := r.updater()
	u.Key = nil
	if _, err := u.Apply(); err == nil || !strings.Contains(err.Error(), "pins no release key") {
		t.Errorf("no key: %v", err)
	}
	if _, err := newRig(t).updater().Apply(); err != ErrNothing {
		t.Errorf("an empty stage: %v", err)
	}
}
