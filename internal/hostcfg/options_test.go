package hostcfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readWith loads a config with the given top-level fields and one read.
func readWith(t *testing.T, top string, argv []string, params string) error {
	t.Helper()
	b, _ := json.Marshal(argv)
	_, err := Parse([]byte(cfg(`"read_ceiling": "auto", `+top, read(string(b), params))))
	return err
}

// Each tool takes a positive list of options: whatever is not listed is refused, whether the tool kills sockets,
// writes a file, resets a GPU, names a root or a path, or prints other processes' environments.
func TestReadOptionsArePositive(t *testing.T) {
	d := t.TempDir()
	cmd := func(name, args string) []string { return append([]string{bin(t, d, name)}, strings.Fields(args)...) }
	for what, argv := range map[string][]string{
		"ss -K":                   cmd("ss", "-K"),
		"ss --kill":               cmd("ss", "--kill"),
		"ss -tK":                  cmd("ss", "-tK"),
		"ss -D file":              cmd("ss", "-D /tmp/x"),
		"ss --diag file":          cmd("ss", "--diag /tmp/x"),
		"ss --dia file":           cmd("ss", "--dia /tmp/x"),
		"ss a filter":             cmd("ss", "-t state established"),
		"nvidia-smi -pm 1":        cmd("nvidia-smi", "-pm 1"),
		"nvidia-smi -r":           cmd("nvidia-smi", "-r"),
		"nvidia-smi --gpu-reset":  cmd("nvidia-smi", "--gpu-reset"),
		"nvidia-smi -pl 100":      cmd("nvidia-smi", "-pl 100"),
		"nvidia-smi bad query":    cmd("nvidia-smi", "--query-gpu name;id"),
		"journalctl cursor-file":  cmd("journalctl", "--cursor-file /tmp/x"),
		"journalctl --file":       cmd("journalctl", "--file /var/log/x.journal"),
		"journalctl --root":       cmd("journalctl", "--root /srv/x"),
		"journalctl --directory":  cmd("journalctl", "--directory /srv/x"),
		"journalctl -D":           cmd("journalctl", "-D /srv/x"),
		"journalctl bad format":   cmd("journalctl", "-o export"),
		"journalctl a match":      cmd("journalctl", "_UID=0"),
		"cat environ":             cmd("cat", "/proc/1/environ"),
		"cat self environ":        cmd("cat", "/proc/self/environ"),
		"cat shadow":              cmd("cat", "/etc/shadow"),
		"head shadow":             cmd("head", "-n 5 /etc/shadow"),
		"tail the agent's state":  cmd("tail", "-n 5 /var/db/flotilla-host/key"),
		"tail the agent's audit":  cmd("tail", "-n 5 /var/log/flotilla-host/audit.jsonl"),
		"cat dot dot":             cmd("cat", "/var/log/../../etc/shadow"),
		"cat unclean":             cmd("cat", "/var/log//x"),
		"cat relative":            cmd("cat", "log/x"),
		"cat a proc pid":          cmd("cat", "/proc/12345/environ"),
		"cat proc sys elsewhere":  cmd("cat", "/proc/sys/kernel/x"),
		"cat an enum path":        append(cmd("cat", ""), "{x}"),
		"wc files0-from":          cmd("wc", "--files0-from /etc/x"),
		"du files0-from":          cmd("du", "--files0-from /etc/x"),
		"wc a path outside":       cmd("wc", "-l /etc/passwd"),
		"head -c is count only":   cmd("head", "-c abc /var/log/x"),
		"head -q":                 cmd("head", "-q /var/log/x"),
		"tail --pid":              cmd("tail", "--pid 1 /var/log/x"),
		"ps eww":                  cmd("ps", "eww"),
		"ps aux":                  cmd("ps", "aux"),
		"ps -eo args":             cmd("ps", "-eo args"),
		"ps -o cmd":               cmd("ps", "-e -o pid,cmd"),
		"ps -o command":           cmd("ps", "-e -o command"),
		"ps -o environ":           cmd("ps", "-e -o environ"),
		"ps -e e":                 cmd("ps", "-e e"),
		"ps -o columns unlisted":  cmd("ps", "-e -o pid,wchan"),
		"ps --sort args":          cmd("ps", "-e --sort args"),
		"systemctl --root":        cmd("systemctl", "status --root /srv/x"),
		"systemctl --user":        cmd("systemctl", "status --user"),
		"systemctl -H":            cmd("systemctl", "status -H x"),
		"systemctl a path unit":   cmd("systemctl", "status /etc/x"),
		"systemctl --output":      cmd("systemctl", "show --output x"),
		"df --output bad":         cmd("df", "--output=bogus"),
		"df -B bad":               cmd("df", "-B x/y"),
		"stat -c":                 cmd("stat", "-c %n /etc/x"),
		"ls --color=x":            cmd("ls", "--color=always"),
		"du -X":                   cmd("du", "-X /etc/x"),
		"lsblk -o bad":            cmd("lsblk", "-o bogus"),
		"findmnt --target abbrev": cmd("findmnt", "--tar /"),
		"free -s":                 cmd("free", "-s 1"),
		"uptime -x":               cmd("uptime", "-x"),
		"df on a proc pid":        cmd("df", "/proc/1/root"),
		"ls a proc self":          cmd("ls", "-l /proc/self/fd"),
		"du the agent's state":    cmd("du", "-s /var/db/flotilla-host"),
	} {
		params := `{}`
		if strings.Contains(strings.Join(argv, " "), "{x}") {
			params = enumOf(`["/var/log/x"]`)
		}
		if err := readBy(t, argv, params); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	for what, argv := range map[string][]string{
		"ss":                  cmd("ss", "-tulnpHsa46"),
		"nvidia-smi query":    cmd("nvidia-smi", "--query-gpu name,memory.used,utilization.gpu --format csv,noheader,nounits -i 0"),
		"nvidia-smi -q":       cmd("nvidia-smi", "-q"),
		"nvidia-smi -L":       cmd("nvidia-smi", "-L"),
		"nvidia-smi apps":     cmd("nvidia-smi", "--query-compute-apps pid,used_memory --format csv"),
		"journalctl":          cmd("journalctl", "-u x.service -n 100 --since -1h --until 2026-12-01 -p err -o short-iso --no-pager -b -k"),
		"journalctl boots":    cmd("journalctl", "--list-boots"),
		"journalctl usage":    cmd("journalctl", "--disk-usage"),
		"journalctl json":     cmd("journalctl", "-o json -n5"),
		"systemctl list":      cmd("systemctl", "list-units --no-pager --plain --all --type service --state failed -n 5"),
		"systemctl timers":    cmd("systemctl", "list-timers --all"),
		"systemctl is-active": cmd("systemctl", "is-active x.service"),
		"ps":                  cmd("ps", "-e -o pid,ppid,user,uid,rss,vsz,pcpu,pmem,etimes,stat,comm --sort -rss --no-headers"),
		"ps cluster":          cmd("ps", "-eo pid,comm"),
		"df":                  cmd("df", "-hT -x tmpfs --output=source,size,used,avail,target"),
		"df inodes":           cmd("df", "-i /var"),
		"du":                  cmd("du", "-sh -d 1 -x /var"),
		"du all":              cmd("du", "-ahc -d 2 --max-depth 1 /var"),
		"ls":                  cmd("ls", "-lahS /var/log"),
		"stat":                cmd("stat", "-L /var/log"),
		"findmnt":             cmd("findmnt", "-l -n -o TARGET,SOURCE,FSTYPE -t ext4"),
		"lsblk":               cmd("lsblk", "-f -b -d -o NAME,SIZE,TYPE,FSTYPE"),
		"free":                cmd("free", "-hwt"),
		"uptime":              cmd("uptime", "-p"),
		"cat meminfo":         cmd("cat", "/proc/meminfo"),
		"cat loadavg":         cmd("cat", "/proc/loadavg"),
		"cat mounts":          cmd("cat", "/proc/mounts"),
		"cat pressure":        cmd("cat", "/proc/pressure/memory"),
		"cat fs":              cmd("cat", "/proc/sys/fs/file-nr"),
		"cat btrfs sys":       cmd("cat", "/sys/fs/btrfs/x/allocation/data/total_bytes"),
		"head":                cmd("head", "-n 5 -c 100 /var/log/syslog"),
		"tail":                cmd("tail", "-n20 /var/log/syslog"),
		"wc":                  cmd("wc", "-lwc /var/log/syslog"),
	} {
		if err := readBy(t, argv, `{}`); err != nil {
			t.Errorf("%s: refused: %v", what, err)
		}
	}
	// an enum fills an option's value, never a path to cat
	if err := readBy(t, cmd("systemctl", "status {x}"), enumOf(`["a.service"]`)); err != nil {
		t.Error(err)
	}
	if err := readBy(t, cmd("ps", "-e -o {x}"), enumOf(`["pid,comm"]`)); err != nil {
		t.Error(err)
	}
	if err := readBy(t, cmd("ps", "-e -o {x}"), enumOf(`["pid,args"]`)); err == nil {
		t.Error("an enum value in ps's column position: accepted args")
	}
}

// The files a read's cat, head, tail and wc may open: literal, clean, under a fixed set of prefixes or the config's
// own read_files_dir, never the agent's own state, and the link a path is must stay inside them.
func TestReadFilePaths(t *testing.T) {
	d := t.TempDir()
	cat := func(p string) []string { return []string{bin(t, d, "cat"), p} }
	top := `"read_files_dir": "/var/lib/flotilla-reads", `
	if err := readWith(t, top, cat("/var/lib/flotilla-reads/engine.txt"), `{}`); err != nil {
		t.Errorf("a file in read_files_dir: %v", err)
	}
	if err := readBy(t, cat("/var/lib/flotilla-reads/engine.txt"), `{}`); err == nil {
		t.Error("read_files_dir unset: accepted")
	}
	slack := `"slack": {"bot_token_file": "/etc/tokens/bot", "app_token_file": "/etc/tokens/app", "channel": "C0123456789"}, `
	if err := readWith(t, `"read_files_dir": "/etc/tokens", `+slack, cat("/etc/tokens/bot"), `{}`); err == nil {
		t.Error("a Slack token file: accepted")
	}
	for _, dir := range []string{"/", "/etc", "/etc/x", "/root", "/proc", "/sys/fs", "/var/db/flotilla-host", "relative", "/var/../etc"} {
		if err := readWith(t, `"read_files_dir": "`+dir+`", `, cat("/var/log/x"), `{}`); err == nil {
			t.Errorf("read_files_dir %q: accepted", dir)
		}
	}
}

func TestReadPathOK(t *testing.T) {
	rc := readCtx{filesDir: "/var/lib/reads"}
	for _, p := range []string{"/var/log/syslog", "/var/log/a/b.log", "/proc/meminfo", "/proc/loadavg", "/proc/mounts", "/proc/pressure/cpu",
		"/proc/sys/fs/file-nr", "/sys/fs/btrfs/uuid/x", "/var/lib/reads/engine.txt"} {
		if err := rc.readPath(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"", "/", "/var/log", "/var/log/", "/etc/shadow", "/proc/1/environ", "/proc/self/environ", "/proc/thread-self/x",
		"/var/log/../x", "/var/log//x", "/var/log/x/", "/proc/meminfo/x/../y", "/var/db/flotilla-host/key", "/var/log/flotilla-host/audit.jsonl",
		"/var/lib/reads", "/var/lib/readsx/y", "/proc/sys/kernel/hostname", "/sys/fs/cgroup/x", "var/log/x", "/var/log/a b"} {
		if err := rc.readPath(p); err == nil {
			t.Errorf("%q: accepted", p)
		}
	}
	rc.protected = []string{"/var/log/secret.token"}
	if err := rc.readPath("/var/log/secret.token"); err == nil {
		t.Error("a protected file: accepted")
	}
}

// argv[0] lives in a system directory, after its links are resolved.
func TestReadCommandDirectory(t *testing.T) {
	d := t.TempDir()
	good := bin(t, d, "df")
	other := t.TempDir()
	loose := filepath.Join(other, "df")
	if err := os.WriteFile(loose, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := readBy(t, []string{good}, `{}`); err != nil {
		t.Errorf("a command in a system directory: %v", err)
	}
	if err := readBy(t, []string{loose}, `{}`); err == nil {
		t.Error("a command outside the system directories: accepted")
	}
	// a link in a system directory to a command outside them resolves outside
	link := filepath.Join(d, "ls")
	if err := os.Symlink(loose, link); err != nil {
		t.Fatal(err)
	}
	if err := readBy(t, []string{link}, `{}`); err == nil {
		t.Error("a link out of the system directories: accepted")
	}
}
