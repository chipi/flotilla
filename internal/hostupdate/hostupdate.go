// Package hostupdate is the host agent's self-update (ADR-0006 §9, amended 2026-12-03). The agent, as its own
// unprivileged user, stages flotillad's signed build of itself in its state directory, then runs the one sudoers line
// its config always generates, `flotilla-host update`. That runs as root the installed, root-owned binary, which installs
// the stage only when the release key pinned in it signed the build, for this platform, signed after itself. Root only
// reads the stage, inside it (os.Root), regular files only, and installs the copy it checked. The agent cannot widen
// anything: what it stages is a release CI signed, or nothing is installed.
package hostupdate

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/chipi/flotilla/internal/hostwire"
	"github.com/chipi/flotilla/internal/release"
)

// The stage, under the agent's state directory.
const (
	Dir      = "update"
	Binary   = "flotilla-host"
	Manifest = "flotilla-host.manifest"
	Sig      = "flotilla-host.sig"
	Ready    = "ready" // written last: the version staged
	part     = "flotilla-host.part"
)

// MaxBinary bounds what is staged and what the updater reads.
const MaxBinary = 128 << 20

// versionRe is what a version may be in the stage's ready file: a tag (sha-<7>, or the e2e's), nothing a path or a line could hold.
var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Stager is the agent's side. It checks the manifest itself before taking the binary (not a security boundary: the
// updater checks again as root), so a build the updater would refuse is neither downloaded nor asked for twice.
// Its methods are called from the session's reader only.
type Stager struct {
	State   string // the agent's state directory
	Key     ed25519.PublicKey
	Version string // the running agent's
	Built   int64
	OS      string
	Arch    string

	want    string
	mu      sync.Mutex // refused, which Refused may read from another goroutine
	refused map[string]string
	f       *os.File
	offset  int64
}

func (s *Stager) dir() string { return filepath.Join(s.State, Dir) }

func (s *Stager) staged() string {
	b, err := os.ReadFile(filepath.Join(s.dir(), Ready))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Clean clears a stage the running agent is already the build of (the updater installed it and the service restarted).
func (s *Stager) Clean() {
	if v := s.staged(); v != "" && v == s.Version {
		s.clear()
	}
}

func (s *Stager) clear() {
	for _, n := range []string{Ready, Manifest, Sig, Binary, part, Ready + ".tmp"} {
		os.Remove(filepath.Join(s.dir(), n))
	}
}

// Ask reports whether to ask flotillad for version: another version than this agent's, a release, not already staged
// (the updater has it), and not refused before by this agent.
func (s *Stager) Ask(version string) bool {
	if len(s.Key) != ed25519.PublicKeySize || version == "" || version == s.Version || !versionRe.MatchString(version) {
		return false
	}
	s.mu.Lock()
	_, ok := s.refused[version]
	s.mu.Unlock()
	if ok {
		return false
	}
	return s.staged() != version
}

// Want records the version the agent asked for; chunks for anything else are dropped.
func (s *Stager) Want(version string) {
	s.reset()
	s.want = version
}

// Refused is why the agent did not stage version, or "".
func (s *Stager) Refused(version string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[version]
}

func (s *Stager) refuse(why string) error {
	s.mu.Lock()
	if s.refused == nil {
		s.refused = map[string]string{}
	}
	s.refused[s.want] = why
	s.mu.Unlock()
	s.want = ""
	s.reset()
	return errors.New(why)
}

func (s *Stager) reset() {
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	s.offset = 0
}

// Chunk stages one update frame. done is true once the whole build is staged: the agent then runs the updater.
// A chunk after a refusal, or one nobody asked for, is dropped with no error.
func (s *Stager) Chunk(b hostwire.UpdateBody) (done bool, err error) {
	if s.want == "" {
		return false, nil
	}
	if b.Error != "" {
		return false, s.refuse("flotillad has no build: " + b.Error)
	}
	if b.Size <= 0 || b.Size > MaxBinary || b.Offset != s.offset || b.Offset+int64(len(b.Data)) > b.Size || len(b.Data) == 0 {
		return false, s.refuse(fmt.Sprintf("an update chunk out of order (offset %d, size %d, have %d)", b.Offset, b.Size, s.offset))
	}
	if b.Offset == 0 {
		m, err := release.Verify(s.Key, b.Manifest, b.Sig)
		switch {
		case err != nil:
			return false, s.refuse(err.Error())
		case m.Version != s.want:
			return false, s.refuse(fmt.Sprintf("signed as %s, asked for %s", m.Version, s.want))
		case m.OS != s.OS || m.Arch != s.Arch:
			return false, s.refuse(fmt.Sprintf("a build for %s/%s, this host is %s/%s", m.OS, m.Arch, s.OS, s.Arch))
		case m.Built <= s.Built:
			return false, s.refuse(fmt.Sprintf("%s (signed %d) is not newer than this agent (signed %d)", m.Version, m.Built, s.Built))
		}
		if err := os.MkdirAll(s.dir(), 0o700); err != nil {
			return false, err
		}
		s.clear()
		f, err := os.OpenFile(filepath.Join(s.dir(), part), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return false, err
		}
		s.f = f
	}
	if _, err := s.f.Write(b.Data); err != nil {
		s.reset()
		return false, err
	}
	s.offset += int64(len(b.Data))
	if s.offset < b.Size {
		return false, nil
	}
	err = s.f.Sync()
	s.reset()
	if err != nil {
		return false, err
	}
	d := s.dir()
	if err := os.WriteFile(filepath.Join(d, Manifest), b.Manifest, 0o600); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(d, Sig), b.Sig, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(filepath.Join(d, part), filepath.Join(d, Binary)); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(d, Ready+".tmp"), []byte(s.want+"\n"), 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(filepath.Join(d, Ready+".tmp"), filepath.Join(d, Ready)); err != nil {
		return false, err
	}
	s.want = ""
	return true, nil
}

// Updater is the root side: Apply installs the staged build over Bin, or says why not.
type Updater struct {
	State string            // the agent's state directory (the agent's own: nothing in it is trusted)
	Bin   string            // the installed binary, in a root-owned directory
	Key   ed25519.PublicKey // the release key pinned in the running binary
	Built int64             // the running binary's signing time (0: not a signed build)
	OS    string
	Arch  string
}

// ErrNothing: no build is staged.
var ErrNothing = errors.New("nothing staged")

// readIn reads name inside r, at most max bytes, refusing anything but a regular file.
func readIn(r *os.Root, name string, max int64) ([]byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a FIFO the agent left must not block root
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is over %d bytes", name, max)
	}
	return b, nil
}

// Apply installs the staged build and returns its version, ErrNothing when none is staged, or why it was refused. It
// writes nothing in the stage: the agent clears it once it runs the new build.
func (u *Updater) Apply() (string, error) {
	if len(u.Key) != ed25519.PublicKeySize {
		return "", errors.New("this binary pins no release key")
	}
	r, err := os.OpenRoot(filepath.Join(u.State, Dir))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNothing
	}
	if err != nil {
		return "", err
	}
	defer r.Close()
	ready, err := readIn(r, Ready, 64)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNothing
	}
	if err != nil {
		return "", err
	}
	mb, err := readIn(r, Manifest, 4<<10)
	if err != nil {
		return "", err
	}
	sig, err := readIn(r, Sig, 1<<10)
	if err != nil {
		return "", err
	}
	m, err := release.Verify(u.Key, mb, sig)
	if err != nil {
		return "", err
	}
	if want := strings.TrimSpace(string(ready)); want != m.Version {
		return "", fmt.Errorf("staged as %s, signed as %s", want, m.Version)
	}
	bin, err := readIn(r, Binary, MaxBinary)
	if err != nil {
		return "", err
	}
	// the copy read here is the one checked and installed: what the agent does to the stage after this does not matter
	if err := m.Accept(bin, u.OS, u.Arch, u.Built); err != nil {
		return "", err
	}
	tmp := u.Bin + ".new" // beside the binary, so the rename is atomic
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	_, err = f.Write(bin)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o755)
	}
	if err == nil {
		err = os.Rename(tmp, u.Bin)
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	return m.Version, nil
}

// Pending reports whether version is staged and not yet running: the updater refused it or never ran, and the agent may
// run it again once per start (a fixed sudoers line, say), without fetching the build again.
func (s *Stager) Pending(version string) bool {
	return version != "" && version != s.Version && s.staged() == version
}
