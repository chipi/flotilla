package hostagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chipi/flotilla/internal/hostlink"
	"github.com/chipi/flotilla/internal/hostupdate"
	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/release"
)

// releases writes flotillad's signed build for linux/amd64 into a releases directory.
func releases(t *testing.T, key ed25519.PrivateKey, version string, bin []byte) string {
	d := t.TempDir()
	s := sha256.Sum256(bin)
	body, sig, err := release.Sign(key, release.Manifest{Version: version, Built: 200, OS: "linux", Arch: "amd64", SHA256: hex.EncodeToString(s[:])})
	if err != nil {
		t.Fatal(err)
	}
	b, m, g := hostlink.ReleaseFiles(d, "linux", "amd64")
	os.WriteFile(b, bin, 0o644)
	os.WriteFile(m, body, 0o644)
	os.WriteFile(g, sig, 0o644)
	return d
}

func runResult(a *Agent) (<-chan error, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	return done, cancel
}

func TestAnAgentBehindFlotilladFetchesItsSignedBuildAndEndsForTheRestart(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	bin := bytes.Repeat([]byte("0123456789abcdef"), (2*hostwire.UpdateChunk+12345)/16) // three chunks
	dir := releases(t, key, "sha-abcdef1", bin)
	w := newWorld(t, func(s *hostlink.Server) { s.Version, s.Releases = "sha-abcdef1", dir })
	a := w.agent(t, "host-01", &fakeExec{})
	a.Version = "sha-0000001"
	state, installed := t.TempDir(), filepath.Join(t.TempDir(), "flotilla-host")
	os.WriteFile(installed, []byte("old"), 0o755)
	a.Stage = &hostupdate.Stager{State: state, Key: pub, Version: a.Version, Built: 100, OS: "linux", Arch: "amd64"}
	u := &hostupdate.Updater{State: state, Bin: installed, Key: pub, Built: 100, OS: "linux", Arch: "amd64"}
	a.Apply = func(context.Context) error { _, err := u.Apply(); return err } // as sudo flotilla-host update does
	done, cancel := runResult(a)
	defer cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUpdated) {
			t.Fatalf("Run ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not update within 10 s")
	}
	if got, _ := os.ReadFile(installed); !bytes.Equal(got, bin) {
		t.Errorf("installed %d bytes, want flotillad's %d", len(got), len(bin))
	}
}

func TestAnAgentDoesNotAskTwiceForABuildFlotilladDoesNotHave(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	var buf lockedBuf
	w := newWorld(t, func(s *hostlink.Server) { s.Version = "sha-abcdef1"; s.Log = quietTo(&buf) })
	a := w.agent(t, "host-01", &fakeExec{})
	a.Version = "sha-0000001"
	a.Stage = &hostupdate.Stager{State: t.TempDir(), Key: pub, Version: a.Version, Built: 100, OS: "linux", Arch: "amd64"}
	var applied atomic.Bool
	a.Apply = func(context.Context) error { applied.Store(true); return nil }
	run(t, a)
	waitFor(t, "the agent's refusal of the missing build", func() bool { return a.Stage.Refused("sha-abcdef1") != "" })
	if !strings.Contains(a.Stage.Refused("sha-abcdef1"), "carries no signed agent builds") {
		t.Errorf("refused: %s", a.Stage.Refused("sha-abcdef1"))
	}
	if a.Stage.Ask("sha-abcdef1") || applied.Load() {
		t.Error("asked again, or ran the updater with nothing staged")
	}
	waitFor(t, "the agent to stay connected", connected(w, "host-01"))
}

func TestAnAgentAtFlotilladsVersionAsksForNothing(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	var buf lockedBuf
	w := newWorld(t, func(s *hostlink.Server) { s.Version = "sha-abcdef1"; s.Log = quietTo(&buf) })
	a := w.agent(t, "host-01", &fakeExec{})
	a.Version = "sha-abcdef1"
	a.Stage = &hostupdate.Stager{State: t.TempDir(), Key: pub, Version: a.Version, OS: "linux", Arch: "amd64"}
	a.Apply = func(context.Context) error { t.Error("the updater ran"); return nil }
	run(t, a)
	waitFor(t, "the agent to connect", connected(w, "host-01"))
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(buf.String(), "host update") {
		t.Errorf("flotillad sent an update: %s", buf.String())
	}
}

func quietTo(b *lockedBuf) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }
