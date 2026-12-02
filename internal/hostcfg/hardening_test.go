package hostcfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readWithAgent(t *testing.T, ap AgentPaths, top string, argv []string, params string) error {
	t.Helper()
	b, _ := json.Marshal(argv)
	_, err := ParseWith([]byte(cfg(`"read_ceiling": "auto", `+top, read(string(b), params))), ap)
	return err
}

// The agent's own state, audit log and key are refused wherever its flags put them, not only under the default
// names.
func TestReadsAvoidTheAgentsOwnFiles(t *testing.T) {
	d := t.TempDir()
	ap := AgentPaths{State: "/var/log/agent", Audit: "/var/log/agent2/audit.jsonl", Key: "/var/log/agent/key.pem"}
	cat := func(p string) []string { return []string{bin(t, d, "cat"), p} }
	for _, p := range []string{"/var/log/agent/key.pem", "/var/log/agent/executions.db", "/var/log/agent2/audit.jsonl", "/var/log/agent2/audit.jsonl.1"} {
		if err := readWithAgent(t, ap, ``, cat(p), `{}`); err == nil {
			t.Errorf("%s: accepted", p)
		}
	}
	if err := readWithAgent(t, ap, ``, cat("/var/log/syslog"), `{}`); err != nil {
		t.Errorf("an ordinary log: %v", err)
	}
	du := []string{bin(t, d, "du"), "-s", "/srv/state"}
	if err := readWithAgent(t, AgentPaths{State: "/srv/state"}, ``, du, `{}`); err == nil {
		t.Error("du of the state directory: accepted")
	}
	// an audit log straight in /var/log protects its own files, not every log
	ap = AgentPaths{State: "/srv/state", Audit: "/var/log/flotilla-audit.jsonl"}
	if err := readWithAgent(t, ap, ``, cat("/var/log/flotilla-audit.jsonl"), `{}`); err == nil {
		t.Error("the audit file in /var/log: accepted")
	}
	if err := readWithAgent(t, ap, ``, cat("/var/log/syslog"), `{}`); err != nil {
		t.Errorf("another log beside the audit file: %v", err)
	}
}

// A value is never an option in disguise: it starts with a letter or a digit, except where a leading '-' is the
// documented value (--since -1h, --sort -rss).
func TestReadValuesAreNotOptions(t *testing.T) {
	d := t.TempDir()
	cmd := func(name, args string) []string { return append([]string{bin(t, d, name)}, strings.Fields(args)...) }
	for what, argv := range map[string][]string{
		"nvidia-smi -i -r":      cmd("nvidia-smi", "-i -r"),
		"nvidia-smi -i {x}":     cmd("nvidia-smi", "-i {x}"),
		"journalctl -u -f":      cmd("journalctl", "-u -f"),
		"journalctl --unit -f":  cmd("journalctl", "--unit -f"),
		"journalctl -u {x}":     cmd("journalctl", "-u {x}"),
		"df -x -a":              cmd("df", "-x -a"),
		"findmnt -t -x":         cmd("findmnt", "-t -x"),
		"systemctl status -x":   cmd("systemctl", "status -t -x"),
		"systemctl status -h":   cmd("systemctl", "status -h"),
		"systemctl a dash unit": cmd("systemctl", "status -x.service"),
	} {
		if err := readBy(t, argv, enumOf(`["-r"]`)); err == nil && strings.Contains(strings.Join(argv, " "), "{x}") {
			t.Errorf("%s: accepted an enum value that starts with -", what)
		}
		if strings.Contains(strings.Join(argv, " "), "{x}") {
			continue
		}
		if err := readBy(t, argv, `{}`); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	for what, argv := range map[string][]string{
		"journalctl --since -1h": cmd("journalctl", "--since -1h"),
		"ps --sort -rss":         cmd("ps", "-e --sort -rss"),
		"nvidia-smi -i 0":        cmd("nvidia-smi", "-i 0"),
		"nvidia-smi -i a-b":      cmd("nvidia-smi", "-i GPU-1a2b"),
	} {
		if err := readBy(t, argv, `{}`); err != nil {
			t.Errorf("%s: refused: %v", what, err)
		}
	}
}

// systemctl's properties are a fixed list, and show names them: a bare show prints the whole manager, Environment
// included.
func TestReadSystemctlProperties(t *testing.T) {
	d := t.TempDir()
	cmd := func(args string) []string { return append([]string{bin(t, d, "systemctl")}, strings.Fields(args)...) }
	for what, args := range map[string]string{
		"Environment":          "show -p Environment x.service",
		"EnvironmentFile":      "show --property EnvironmentFile x.service",
		"a list holding it":    "show -p MainPID,Environment x.service",
		"another property":     "show -p ExecStart x.service",
		"a bare show":          "show x.service",
		"a bare show of all":   "show",
		"a bare show, options": "show --no-pager x.service",
		"status -p env":        "status -p Environment x.service",
	} {
		if err := readBy(t, cmd(args), `{}`); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	for what, args := range map[string]string{
		"the listed ones":  "show -p ActiveState,SubState,LoadState,UnitFileState,MainPID x.service",
		"timestamps":       "show --property ExecMainStartTimestamp,ExecMainStatus,NRestarts,ActiveEnterTimestamp x.service",
		"memory and cpu":   "show -p MemoryCurrent,CPUUsageNSec,Result x.service",
		"status as before": "status x.service",
	} {
		if err := readBy(t, cmd(args), `{}`); err != nil {
			t.Errorf("%s: refused: %v", what, err)
		}
	}
}

// At run time, before each read, the command and every path are resolved again: a link swapped in since the config
// loaded is refused.
func TestRecheckReadAtRunTime(t *testing.T) {
	d := t.TempDir()
	reads := filepath.Join(d, "reads")
	if err := os.Mkdir(reads, 0o755); err != nil {
		t.Fatal(err)
	}
	cat := bin(t, d, "cat")
	elsewhere := t.TempDir()
	outside := filepath.Join(elsewhere, "cat")
	if err := os.WriteFile(outside, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]string{cat, filepath.Join(reads, "engine.txt")})
	c, err := Parse([]byte(cfg(`"read_ceiling": "auto", "read_files_dir": "`+reads+`", `, read(string(b), `{}`))))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(reads, "engine.txt")
	if err := os.WriteFile(file, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.RecheckRead([]string{cat, file}); err != nil {
		t.Fatalf("an unchanged read: %v", err)
	}
	// the file becomes a link to somewhere a read may not open
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hostname", file); err != nil {
		t.Fatal(err)
	}
	if err := c.RecheckRead([]string{cat, file}); err == nil {
		t.Error("a path swapped for a link out of the allowed places: accepted")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	// the command becomes a link to a command outside the system directories
	if err := os.Remove(cat); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, cat); err != nil {
		t.Fatal(err)
	}
	if err := c.RecheckRead([]string{cat, file}); err == nil {
		t.Error("a command swapped for a link out of the system directories: accepted")
	}
	if err := c.RecheckRead([]string{"relative/cat"}); err == nil {
		t.Error("a relative command: accepted")
	}
}

// A config with reads is never loaded without knowing where the agent keeps its own files: an empty AgentPaths
// would drop their protection without a word. Parse and Load fill in the agent's defaults.
func TestReadsNeedTheAgentsPaths(t *testing.T) {
	d := t.TempDir()
	argv := []string{bin(t, d, "cat"), "/var/log/agent/key.pem"}
	for what, ap := range map[string]AgentPaths{
		"none":     {},
		"no audit": {State: "/var/log/agent"},
		"no state": {Audit: "/var/log/agent2/audit.jsonl"},
	} {
		if err := readWithAgent(t, ap, ``, []string{bin(t, d, "cat"), "/var/log/syslog"}, `{}`); err == nil {
			t.Errorf("%s: a read loaded without the agent's paths", what)
		}
	}
	if err := readWithAgent(t, AgentPaths{State: "/var/log/agent", Audit: "/var/log/agent2/audit.jsonl"}, ``, argv, `{}`); err == nil {
		t.Error("the key under the state directory: accepted")
	}
	b, _ := json.Marshal([]string{bin(t, d, "cat"), DefaultAgentPaths.State + "/key.pem"})
	if _, err := Parse([]byte(cfg(`"read_ceiling": "auto", `, read(string(b), `{}`)))); err == nil {
		t.Error("Parse: the default state directory is not protected")
	}
}
