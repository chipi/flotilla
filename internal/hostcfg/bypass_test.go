package hostcfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// bin is an executable file called name in dir, standing in for a command a host might list.
func bin(t *testing.T, dir, name string) string {
	t.Helper()
	registerDir(t, dir)
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// registerDir lets the commands a test puts in dir count as living in a system directory.
func registerDir(t *testing.T, dir string) {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ReadToolDirs, real) {
		return
	}
	old, oldTrusted := ReadToolDirs, ReadPathTrusted
	ReadToolDirs = append(append([]string(nil), old...), real)
	ReadPathTrusted = TrustForTest(oldTrusted, real)
	t.Cleanup(func() { ReadToolDirs, ReadPathTrusted = old, oldTrusted })
}

func readBy(t *testing.T, argv []string, params string) error {
	t.Helper()
	b, _ := json.Marshal(argv)
	_, err := Parse([]byte(cfg(`"read_ceiling": "auto", `, read(string(b), params))))
	return err
}

// Each of these was accepted by the denylist the first review found it past.
func TestReadBypassesRefused(t *testing.T) {
	d := t.TempDir()
	enum := func(vals string) string { return `{"x": {"kind": "enum", "values": ` + vals + `}}` }
	link := filepath.Join(d, "ls")
	if err := os.Symlink(bin(t, d, "sudo"), link); err != nil {
		t.Fatal(err)
	}
	for what, tc := range map[string]struct {
		argv   []string
		params string
	}{
		"upper-case SUDO":             {[]string{bin(t, d, "SUDO"), "-n", "/usr/bin/df"}, `{}`},
		"sudo-rs":                     {[]string{bin(t, d, "sudo-rs"), "/usr/bin/df"}, `{}`},
		"nsenter into pid 1":          {[]string{bin(t, d, "nsenter"), "-t", "1", "-m", "/bin/cat", "/etc/shadow"}, `{}`},
		"systemd-run":                 {[]string{bin(t, d, "systemd-run"), "--pipe", "/bin/id"}, `{}`},
		"curl to DOCKER.SOCK":         {[]string{bin(t, d, "curl"), "--unix-socket", "/run/docker.SOCK", "http://x/"}, `{}`},
		"env with listed names":       {[]string{bin(t, d, "env"), "{x}"}, enum(`["sudo", "docker"]`)},
		"an enum naming sudo":         {[]string{bin(t, d, "df"), "{x}"}, enum(`["sudo"]`)},
		"an enum naming docker":       {[]string{bin(t, d, "df"), "{x}"}, enum(`["DOCKER"]`)},
		"a symlink to sudo":           {[]string{link, "/usr/bin/df"}, `{}`},
		"an enum value --rotate":      {[]string{bin(t, d, "df"), "{x}"}, enum(`["--rotate"]`)},
		"an enum value with a space":  {[]string{bin(t, d, "df"), "{x}"}, enum(`["a b"]`)},
		"find -exec":                  {[]string{bin(t, d, "find"), "/var", "-exec", "/bin/id"}, `{}`},
		"a -exec element":             {[]string{bin(t, d, "df"), "-exec"}, `{}`},
		"a -c element":                {[]string{bin(t, d, "df"), "-c"}, `{}`},
		"a shell":                     {[]string{bin(t, d, "bash"), "/etc/hostname"}, `{}`},
		"an interpreter":              {[]string{bin(t, d, "python3.12"), "/etc/hostname"}, `{}`},
		"xargs":                       {[]string{bin(t, d, "xargs"), "/bin/id"}, `{}`},
		"busybox":                     {[]string{bin(t, d, "busybox"), "df"}, `{}`},
		"ssh":                         {[]string{bin(t, d, "ssh"), "host"}, `{}`},
		"a relative argv[0]":          {[]string{"df", "-h"}, `{}`},
		"an unclean argv[0]":          {[]string{d + "/../" + filepath.Base(d) + "/df"}, `{}`},
		"a command that is not there": {[]string{filepath.Join(d, "missing")}, `{}`},
		"a wildcard literal":          {[]string{bin(t, d, "df"), "/var/*"}, `{}`},
		"a separator literal":         {[]string{bin(t, d, "df"), "a;b"}, `{}`},
	} {
		if err := readBy(t, tc.argv, tc.params); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	// the same shape, harmless, is accepted: the refusals above are for their reasons
	if err := readBy(t, []string{bin(t, d, "du"), "-sh", "{x}"}, enum(`["/var", "/srv"]`)); err != nil {
		t.Fatal(err)
	}
}

func TestReadsPerHour(t *testing.T) {
	good := read(`["/usr/bin/df"]`, `{}`)
	c, err := Parse([]byte(cfg(`"read_ceiling": "auto", `, good)))
	if err != nil || c.ReadsPerHour != 30 {
		t.Fatalf("default: %+v %v", c, err)
	}
	c, err = Parse([]byte(cfg(`"read_ceiling": "auto", "reads_per_hour": 5, `, good)))
	if err != nil || c.ReadsPerHour != 5 {
		t.Fatalf("set: %+v %v", c, err)
	}
	if _, err := Parse([]byte(cfg(`"reads_per_hour": -1, `, good))); err == nil {
		t.Fatal("a negative cap accepted")
	}
}
