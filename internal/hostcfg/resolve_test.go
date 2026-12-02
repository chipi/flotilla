package hostcfg

import (
	"os"
	"path/filepath"
	"testing"
)

// A host whose coreutils are links (Debian's gnu-prefixed names, the uutils multi-call binary) reads with them:
// the tool is the name the config writes, and the link's target must be that tool, its gnu name or coreutils.
func TestReadToolThroughCoreutilsLinks(t *testing.T) {
	d := t.TempDir()
	link := func(name, target string) string {
		t.Helper()
		p := filepath.Join(d, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	gnudf := bin(t, d, "gnudf")
	multi := bin(t, d, "coreutils")
	sh := bin(t, d, "sh")
	wc := bin(t, d, "wc")
	sub := filepath.Join(d, "uu")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	registerDir(t, sub)
	uudu := bin(t, sub, "du")
	for _, argv := range [][]string{
		{link("df", gnudf), "-h"},
		{link("free", multi)},
		{link("du", uudu), "-sh", "/var"},
	} {
		if err := readBy(t, argv, `{}`); err != nil {
			t.Errorf("%v: %v", argv, err)
		}
	}
	for _, argv := range [][]string{
		{link("ls", sh)},
		{link("stat", wc)},
		{link("uptime", gnudf)},
		{link("gnudf2", gnudf)},
	} {
		if err := readBy(t, argv, `{}`); err == nil {
			t.Errorf("%v: accepted", argv)
		}
	}
}

// Every link on the way and the binary itself must sit where only root can write: a hop through a directory
// anyone else can change is refused, even when the end is a trusted binary.
func TestReadToolHopThroughUntrustedDir(t *testing.T) {
	d := t.TempDir()
	gnudu := bin(t, d, "gnudu")
	loose := t.TempDir()
	hop := filepath.Join(loose, "du")
	if err := os.Symlink(gnudu, hop); err != nil {
		t.Fatal(err)
	}
	du := filepath.Join(d, "du")
	if err := os.Symlink(hop, du); err != nil {
		t.Fatal(err)
	}
	if err := readBy(t, []string{du, "-sh", "/var"}, `{}`); err == nil {
		t.Error("a link through a directory the agent's user can write: accepted")
	}
	c, err := Parse([]byte(cfg(`"read_ceiling": "auto", `, read(`["`+bin(t, d, "df")+`"]`, `{}`))))
	if err != nil {
		t.Fatal(err)
	}
	if c.RecheckRead([]string{du, "-sh", "/var"}) == nil {
		t.Error("RecheckRead: a link through an untrusted directory: accepted")
	}
}

// The default trust rule holds for a system binary and fails for a file the test user owns.
func TestTrustedChainDefault(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root owns the temp file too")
	}
	for _, p := range []string{"/usr/bin/ls", "/bin/ls"} {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		hops := 0
		if _, err := resolveTrusted(real, &hops); err != nil {
			t.Errorf("%s: %v", real, err)
		}
		break
	}
	f := filepath.Join(t.TempDir(), "df")
	if err := os.WriteFile(f, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	hops := 0
	if _, err := resolveTrusted(f, &hops); err == nil {
		t.Error("a file the test user owns: trusted")
	}
}
