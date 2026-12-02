package hostcfg

import (
	"strings"
	"testing"
)

const keys = `"signing_keys": {"k1": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}`

// cfg is a host config with one action body and the given extra top-level fields.
func cfg(top, action string) string {
	return `{"host": "host-01", "user": "_flotilla", "ceiling": "propose", ` + top + keys + `, "actions": {"disk.usage": ` + action + `}}`
}

func read(argv, params string) string {
	return `{"class": "read", "argv": ` + argv + `, "params": ` + params + `, "per_hour": 6, "timeout": "10s"}`
}

func TestDefaults(t *testing.T) {
	c := load(t)
	if c.ReadCeiling != "off" {
		t.Fatalf("read_ceiling defaults to %q, want off", c.ReadCeiling)
	}
	for n, a := range c.Actions {
		if a.Class != ClassWrite || a.IsRead() {
			t.Errorf("%s: class %q, want write by default", n, a.Class)
		}
	}
}

func TestReadCeilingValues(t *testing.T) {
	body := read(`["/usr/bin/df", "-h"]`, `{}`)
	for _, ok := range []string{"auto", "off"} {
		c, err := Parse([]byte(cfg(`"read_ceiling": "`+ok+`", `, body)))
		if err != nil || c.ReadCeiling != ok {
			t.Errorf("%s: %+v %v", ok, c, err)
		}
	}
	if _, err := Parse([]byte(cfg(`"read_ceiling": "propose", `, body))); err == nil {
		t.Error("read_ceiling propose accepted")
	}
}

func TestGoodRead(t *testing.T) {
	c, err := Parse([]byte(cfg(`"read_ceiling": "auto", `,
		read(`["/usr/bin/du", "-sh", "{dir}"]`, `{"dir": {"kind": "enum", "values": ["/var", "/srv"]}}`))))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Actions["disk.usage"].IsRead() {
		t.Fatal("not a read")
	}
	argv, err := c.Argv("disk.usage", map[string]string{"dir": "/srv"})
	if err != nil || strings.Join(argv, " ") != "/usr/bin/du -sh /srv" {
		t.Fatalf("%v %v", argv, err)
	}
	if _, err := c.Argv("disk.usage", map[string]string{"dir": "/etc"}); err == nil {
		t.Fatal("a value outside the enum")
	}
	// a read adds no sudoers line
	if s, _ := c.Sudoers(); strings.Contains(s, "NOPASSWD") {
		t.Fatalf("sudoers for a read:\n%s", s)
	}
}

func TestReadRefusals(t *testing.T) {
	enum := `{"dir": {"kind": "enum", "values": ["/var"]}}`
	for what, action := range map[string]string{
		"sudo as argv[0]":           read(`["/usr/bin/sudo", "-n", "/usr/bin/df"]`, `{}`),
		"sudo with a relative name": read(`["sudo", "/usr/bin/df"]`, `{}`),
		"sudo later in argv":        read(`["/usr/bin/env", "/usr/bin/sudo", "df"]`, `{}`),
		"sudo in a command line":    read(`["/bin/sh", "-c", "ls && sudo ls"]`, `{}`),
		"doas":                      read(`["/usr/bin/doas", "/usr/bin/df"]`, `{}`),
		"su":                        read(`["/usr/bin/su", "-c", "df"]`, `{}`),
		"pkexec":                    read(`["/usr/bin/pkexec", "/usr/bin/df"]`, `{}`),
		"runuser":                   read(`["/usr/sbin/runuser", "-u", "root", "df"]`, `{}`),
		"docker":                    read(`["/usr/bin/docker", "ps"]`, `{}`),
		"podman":                    read(`["/usr/bin/podman", "ps"]`, `{}`),
		"nerdctl":                   read(`["/usr/local/bin/nerdctl", "ps"]`, `{}`),
		"ctr":                       read(`["/usr/bin/ctr", "containers", "ls"]`, `{}`),
		"crictl":                    read(`["/usr/bin/crictl", "ps"]`, `{}`),
		"docker in a command line":  read(`["/bin/sh", "-c", "docker ps"]`, `{}`),
		"the docker socket":         read(`["/usr/bin/curl", "--unix-socket", "/var/run/docker.sock", "http://x/containers/json"]`, `{}`),
		"the containerd socket":     read(`["/usr/bin/curl", "--unix-socket", "/run/containerd/containerd.sock", "http://x/"]`, `{}`),
		"a pattern parameter":       read(`["/usr/bin/du", "{dir}"]`, `{"dir": {"kind": "pattern", "pattern": "/var/.*"}}`),
		"a this_host parameter":     read(`["/usr/bin/df"]`, `{"host": {"kind": "this_host"}}`),
		"a timeout over a minute":   `{"class": "read", "argv": ["/usr/bin/df"], "params": {}, "per_hour": 6, "timeout": "5m"}`,
		"no rate limit":             `{"class": "read", "argv": ["/usr/bin/df"], "params": {}, "timeout": "10s"}`,
		"no timeout":                `{"class": "read", "argv": ["/usr/bin/df"], "params": {}, "per_hour": 6}`,
		"an unknown class":          `{"class": "peek", "argv": ["/usr/bin/df"], "params": {}, "per_hour": 6, "timeout": "10s"}`,
	} {
		if _, err := Parse([]byte(cfg(`"read_ceiling": "auto", `, action))); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	_ = enum
}

// The same argv is fine as a write: the engine and sudo rules are the read class's.
func TestWriteMayUseSudoAndDocker(t *testing.T) {
	w := `{"argv": ["/usr/bin/sudo", "-n", "-u", "_dockerhost", "/usr/local/bin/docker", "restart", "{name}"],
	  "params": {"name": {"kind": "enum", "values": ["grafana"]}}, "per_hour": 1, "timeout": "1m"}`
	if _, err := Parse([]byte(cfg("", w))); err != nil {
		t.Fatal(err)
	}
}
