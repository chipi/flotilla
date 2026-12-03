package hostlink

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/chipi/flotilla/internal/hostwire"
)

// platformRe is what an update request may name as its os or arch: it becomes part of a file name.
var platformRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

// ReleaseFiles are the paths of the signed build for a platform in a releases directory (ADR-0006 §9): the binary, its
// manifest and the manifest's signature, as the flotillad image carries them.
func ReleaseFiles(dir, goos, goarch string) (bin, manifest, sig string) {
	bin = filepath.Join(dir, "flotilla-host-"+goos+"-"+goarch)
	return bin, bin + ".manifest", bin + ".sig"
}

// sendUpdate answers an agent's update request with flotillad's signed build for its platform, in chunks, or why there
// is none. flotillad vouches for nothing here: the host's updater installs only what the release key signed.
func (s *Server) sendUpdate(c *conn, req hostwire.UpdateRequestBody) {
	fail := func(why string) {
		s.Log.Warn("host update not sent", "host", c.host, "os", req.OS, "arch", req.Arch, "why", why)
		c.write(hostwire.Update, hostwire.UpdateBody{Error: why})
	}
	if s.Releases == "" {
		fail("this flotillad carries no signed agent builds")
		return
	}
	if req.Version != s.Version {
		fail(fmt.Sprintf("flotillad runs %s, not %s", s.Version, req.Version))
		return
	}
	if !platformRe.MatchString(req.OS) || !platformRe.MatchString(req.Arch) {
		fail("no such platform")
		return
	}
	binPath, mPath, sigPath := ReleaseFiles(s.Releases, req.OS, req.Arch)
	m, err1 := os.ReadFile(mPath)
	sig, err2 := os.ReadFile(sigPath)
	f, err3 := os.Open(binPath)
	if err1 != nil || err2 != nil || err3 != nil {
		if f != nil {
			f.Close()
		}
		fail("no signed build for " + req.OS + "/" + req.Arch)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		fail(err.Error())
		return
	}
	buf := make([]byte, hostwire.UpdateChunk)
	for off := int64(0); off < fi.Size(); {
		n, err := io.ReadFull(f, buf)
		if n == 0 {
			fail(fmt.Sprintf("reading the build: %v", err))
			return
		}
		if err := c.write(hostwire.Update, hostwire.UpdateBody{Manifest: m, Sig: sig, Size: fi.Size(), Offset: off, Data: buf[:n]}); err != nil {
			s.Log.Warn("host update interrupted", "host", c.host, "err", err)
			return
		}
		off += int64(n)
	}
	s.Log.Info("host update sent", "host", c.host, "version", s.Version, "os", req.OS, "arch", req.Arch, "bytes", fi.Size())
}
