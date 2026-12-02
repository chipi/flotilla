package hostcfg

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// What a read may run: the commands below, each with a positive list of the options it may take, and nothing else.
// A name denylist loses to the next launcher or writer nobody listed (timeout, nice, sort -o, sed w), and a ban list
// of options loses to the next option (ss -K, nvidia-smi -r, journalctl --cursor-file); a list of what a read may
// be does not. The rules are checked on the argv with each enum value in the position it fills. Long options are
// matched whole: an abbreviation is not on the list, so it is refused. A short option may sit in a cluster (-tulnp),
// each letter on the list, the last one taking the rest of the cluster or the next argument as its value.

// ReadToolDirs are where a read's command is written: system directories. The command may be a link (Debian's
// gnu-prefixed coreutils, the uutils multi-call binary), so where it leads is checked by resolveReadTool. A test adds
// its own directories.
var ReadToolDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// ReadPathTrusted says whether one resolved directory or file on a read command's way can be changed only by root.
// A test replaces it for its own directories.
var ReadPathTrusted = rootOnly

// TrustForTest is ReadPathTrusted for a test that puts commands in dir: dir, what it holds and the directories
// above it are trusted, and anything else is asked of next.
func TrustForTest(next func(string) error, dir string) func(string) error {
	return func(p string) error {
		if p == dir || filepath.Dir(p) == dir || strings.HasPrefix(dir, p+"/") || p == "/" {
			return nil
		}
		return next(p)
	}
}

func rootOnly(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("no owner")
	}
	if st.Uid != 0 {
		return fmt.Errorf("owned by uid %d", st.Uid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("writable by group or others (%v)", fi.Mode().Perm())
	}
	return nil
}

// resolveTrusted resolves p one component at a time, following each link from the directory it sits in, and
// requires every directory it passes and the file it ends at to be root's alone: a link anywhere on the way that
// another user could swap is refused.
func resolveTrusted(p string, hops *int) (string, error) {
	cur := "/"
	if err := ReadPathTrusted(cur); err != nil {
		return "", fmt.Errorf("/: %v", err)
	}
	for _, part := range strings.Split(p, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if *hops++; *hops > 40 {
				return "", fmt.Errorf("%s: too many links", p)
			}
			t, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(t) {
				t = filepath.Join(cur, t)
			}
			if next, err = resolveTrusted(t, hops); err != nil {
				return "", err
			}
		} else if err := ReadPathTrusted(next); err != nil {
			return "", fmt.Errorf("%s: %v", next, err)
		}
		cur = next
	}
	return cur, nil
}

// resolveReadTool names a read's tool by the command as written, which sits in a system directory, and requires
// what it resolves to to be that tool, its gnu-prefixed name or the coreutils multi-call binary (which runs the
// tool named by argv[0]), reached only through paths root alone can change.
func resolveReadTool(cmd string) (string, toolSpec, string, error) {
	if !slices.Contains(ReadToolDirs, filepath.Dir(cmd)) {
		return "", toolSpec{}, "", fmt.Errorf("argv[0] %q: a read's command is written in /usr/bin, /bin, /usr/sbin or /sbin, outside the system directories otherwise", cmd)
	}
	name := strings.ToLower(filepath.Base(cmd))
	tool, ok := readTools[name]
	if !ok {
		return "", toolSpec{}, "", fmt.Errorf("argv[0] %q: a read runs one of df, du, ls, stat, findmnt, lsblk, free, uptime, ps, ss, nvidia-smi, cat, head, tail, wc, systemctl, journalctl, btrfs", cmd)
	}
	hops := 0
	real, err := resolveTrusted(cmd, &hops)
	if err != nil {
		return "", toolSpec{}, "", fmt.Errorf("argv[0] %q resolves through a path outside the system directories: %v", cmd, err)
	}
	if rb := strings.ToLower(filepath.Base(real)); rb != name && rb != "gnu"+name && rb != "coreutils" {
		return "", toolSpec{}, "", fmt.Errorf("argv[0] %q resolves to %q, which is not %s", cmd, real, name)
	}
	return name, tool, real, nil
}

// readSafeRe is what a read's literal or enum value is made of: no space, quote, glob, separator or substitution.
var readSafeRe = regexp.MustCompile(`^[A-Za-z0-9._/@%+=,-]+$`)

var interpRe = regexp.MustCompile(`^(python|perl|ruby|node|php|lua)[0-9.]*$`)

// forbiddenElement is the name check on one argv element or enum value, by its base name.
func forbiddenElement(el string) string {
	b := filepath.Base(strings.ToLower(el))
	switch {
	case escalators[b]:
		return "privilege escalation (" + b + ")"
	case engines[b]:
		return "a container engine (" + b + ")"
	case launchers[b]:
		return b + " runs other commands"
	case interpRe.MatchString(b):
		return "an interpreter (" + b + ")"
	}
	return ""
}

// readCtx is what a read's paths are checked against: the config's own read_files_dir, and the files it holds
// secret (the Slack tokens).
type readCtx struct {
	filesDir  string
	protected []string // a path, or a directory with all under it
	prefixes  []string // files that share a prefix (the audit log and its rotations)
}

// skipResolve is where a link is not followed: /proc and /sys hold links by design.
func skipResolve(p string) bool {
	return strings.HasPrefix(p, "/proc/") || strings.HasPrefix(p, "/sys/")
}

// resolved runs check on the path and, when a link makes it another path, on that too.
func resolved(p string, check func(string) error) error {
	if err := check(p); err != nil {
		return err
	}
	if skipResolve(p) {
		return nil
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
		if err := check(real); err != nil {
			return fmt.Errorf("path %q resolves to %q: %w", p, real, err)
		}
	}
	return nil
}

// withResolved lists each path and, where a link makes it another, that one too.
func withResolved(paths []string) []string {
	out := append([]string(nil), paths...)
	for _, p := range paths {
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
			out = append(out, real)
		}
	}
	return out
}

// agentProtected is the agent's own files: its state directory, key, and audit log (and the directory it sits in
// when that is the agent's own).
func (ap AgentPaths) protected() (under, prefixes []string) {
	for _, p := range []string{ap.State, ap.Key} {
		if p != "" {
			under = append(under, filepath.Clean(p))
		}
	}
	if ap.Audit != "" {
		a := filepath.Clean(ap.Audit)
		prefixes = append(prefixes, a)
		if dir := filepath.Dir(a); !slices.Contains([]string{"/", "/var", "/var/log", "/var/db", "."}, dir) {
			under = append(under, dir)
		}
	}
	return withResolved(under), withResolved(prefixes)
}

var (
	readPrefixes = []string{"/var/log/", "/proc/pressure/", "/proc/sys/fs/", "/sys/fs/btrfs/"}
	readFiles    = []string{"/proc/meminfo", "/proc/loadavg", "/proc/mounts"}
	procPidRe    = regexp.MustCompile(`^/proc/([0-9]+|self|thread-self)(/|$)`)
)

// anyPath checks a path a read names without opening it for content (du, ls, stat, df): clean and absolute, no
// other process's /proc entry, nothing of the agent's own, no protected file.
func (rc readCtx) anyPath(p string) error {
	switch {
	case p == "" || !strings.HasPrefix(p, "/") || filepath.Clean(p) != p || strings.Contains(p, ".."):
		return fmt.Errorf("path %q: absolute and clean, with no ..", p)
	case !readSafeRe.MatchString(p):
		return fmt.Errorf("path %q: plain characters only", p)
	case procPidRe.MatchString(p):
		return fmt.Errorf("path %q: another process's /proc entry", p)
	case strings.Contains(strings.ToLower(p), "flotilla-host"):
		return fmt.Errorf("path %q: the agent's own state", p)
	}
	for _, s := range rc.protected {
		if p == s || strings.HasPrefix(p, s+"/") {
			return fmt.Errorf("path %q: a protected file", p)
		}
	}
	for _, s := range rc.prefixes {
		if strings.HasPrefix(p, s) {
			return fmt.Errorf("path %q: the agent's audit log", p)
		}
	}
	return nil
}

// readPath checks a path whose content a read prints (cat, head, tail, wc): anyPath, and one of the fixed places or
// the config's read_files_dir. A link that resolves is checked again at what it points to.
func (rc readCtx) readPath(p string) error {
	return resolved(p, rc.lexical)
}

func (rc readCtx) lexical(p string) error {
	if err := rc.anyPath(p); err != nil {
		return err
	}
	if slices.Contains(readFiles, p) {
		return nil
	}
	prefixes := readPrefixes
	if rc.filesDir != "" {
		prefixes = append(append([]string(nil), prefixes...), rc.filesDir+"/")
	}
	// where the system links these (macOS: /var is /private/var), the resolved places count too
	for _, pre := range append([]string(nil), prefixes...) {
		if real, err := filepath.EvalSymlinks(strings.TrimSuffix(pre, "/")); err == nil && real+"/" != pre {
			prefixes = append(prefixes, real+"/")
		}
	}
	for _, pre := range prefixes {
		if strings.HasPrefix(p, pre) && len(p) > len(pre) {
			return nil
		}
	}
	return fmt.Errorf("path %q: a read opens /var/log/, /proc/meminfo, /proc/loadavg, /proc/mounts, /proc/pressure/, /proc/sys/fs/, /sys/fs/btrfs/ or the config's read_files_dir", p)
}

// checkFilesDir is the config's read_files_dir: a directory a root-owned timer writes, never a system or secret one.
func checkFilesDir(dir string, protected []string) error {
	if _, err := PathArg(dir); err != nil || filepath.Clean(dir) != dir || strings.Count(dir, "/") < 2 {
		return fmt.Errorf("read_files_dir %q: a clean absolute path of two or more parts", dir)
	}
	for _, bad := range []string{"/etc", "/root", "/home", "/proc", "/sys", "/dev", "/boot", "/usr", "/bin", "/sbin", "/lib", "/var/db", "/var/log"} {
		if dir == bad || strings.HasPrefix(dir, bad+"/") {
			return fmt.Errorf("read_files_dir %q: not under %s", dir, bad)
		}
	}
	if strings.Contains(strings.ToLower(dir), "flotilla-host") {
		return fmt.Errorf("read_files_dir %q: not the agent's own state", dir)
	}
	for _, s := range protected {
		if s == dir || strings.HasPrefix(s, dir+"/") || strings.HasPrefix(dir, s+"/") {
			return fmt.Errorf("read_files_dir %q holds a protected file (%s)", dir, s)
		}
	}
	return nil
}

// optv checks an option's value; nil in an option table means a flag with none.
type optv func(string) bool

type toolSpec struct {
	opts  map[string]optv
	verb  func(string) bool                           // the first argument, when the tool has one
	pos   func(rc readCtx, a string, enum bool) error // a positional argument; nil refuses any
	post  func(args []string) string                  // a rule on the whole argument list
	btrfs bool                                        // checked by checkBtrfs instead
}

func re(expr string) optv {
	r := regexp.MustCompile(expr)
	return func(s string) bool { return len(s) <= 200 && r.MatchString(s) }
}

// in is a comma list whose every part is in the set (case folded when fold is set), with an optional sign.
func in(fold, signed bool, names ...string) optv {
	m := set(names...)
	return func(s string) bool {
		if s == "" || len(s) > 200 {
			return false
		}
		for _, p := range strings.Split(s, ",") {
			if fold {
				p = strings.ToLower(p)
			}
			if signed {
				p = strings.TrimLeft(p, "+-")
			}
			if !m[p] {
				return false
			}
		}
		return true
	}
}

func one(names ...string) optv { m := set(names...); return func(s string) bool { return m[s] } }

var (
	digits  = re(`^[0-9]{1,9}$`)
	word    = re(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	words   = re(`^[A-Za-z0-9][A-Za-z0-9._,-]{0,99}$`)
	sizeVal = re(`^[0-9]{0,6}[KMGT]?$|^[0-9]{1,6}$`)
	whenVal = re(`^[A-Za-z0-9:._+-]{1,40}$`)
	prioVal = re(`^(emerg|alert|crit|err|warning|notice|info|debug|[0-7])(\.\.(emerg|alert|crit|err|warning|notice|info|debug|[0-7]))?$`)
	nvQuery = re(`^[a-z][a-z0-9_.]*(,[a-z][a-z0-9_.]*)*$`)
	nvID    = re(`^[A-Za-z0-9][A-Za-z0-9,-]{0,99}$`)
	unitVal = re(`^[A-Za-z0-9][A-Za-z0-9@._:-]{0,99}$`)
	// show prints the whole manager, Environment included, unless it names its properties from this list
	propVal = in(false, false, "ActiveState", "SubState", "LoadState", "UnitFileState", "MainPID", "ExecMainStartTimestamp",
		"ExecMainStatus", "NRestarts", "MemoryCurrent", "CPUUsageNSec", "ActiveEnterTimestamp", "Result")
	psCols   = in(true, false, "pid", "ppid", "user", "uid", "rss", "vsz", "pcpu", "pmem", "etimes", "stat", "comm")
	psSort   = in(true, true, "pid", "ppid", "user", "uid", "rss", "vsz", "pcpu", "pmem", "etimes", "stat", "comm")
	dfCols   = in(true, false, "source", "fstype", "itotal", "iused", "iavail", "ipcent", "size", "used", "avail", "pcent", "file", "target")
	mntCols  = in(true, false, "target", "source", "fstype", "options", "size", "used", "avail", "use%", "fsroot", "label", "uuid")
	blkCols  = in(true, false, "name", "size", "type", "mountpoint", "fstype", "fsused", "fsavail", "fsuse%", "label", "uuid", "model", "rota", "path", "ro")
	nvFormat = in(true, false, "csv", "noheader", "nounits")
	jFormat  = one("short", "short-iso", "json", "cat")
)

// opts builds an option table: short flags, long flags, and options with a value (keyed with their dashes).
func opts(shorts string, longs string, vals map[string]optv) map[string]optv {
	m := map[string]optv{}
	for _, c := range shorts {
		m["-"+string(c)] = nil
	}
	for _, l := range strings.Fields(longs) {
		m["--"+l] = nil
	}
	for k, v := range vals {
		m[k] = v
	}
	return m
}

func posAny(rc readCtx, a string, _ bool) error { return resolved(a, rc.anyPath) }

// posRead is a path whose content a read prints: written in the config, never an enum value's.
func posRead(rc readCtx, a string, enum bool) error {
	if enum {
		return fmt.Errorf("path %q: a file a read prints is written in the config, not an enum value", a)
	}
	return rc.readPath(a)
}

func posUnit(_ readCtx, a string, _ bool) error {
	if !unitVal(a) {
		return fmt.Errorf("unit %q: a unit name", a)
	}
	return nil
}

var readTools = map[string]toolSpec{
	"df": {opts: opts("hHkmTailP", "human-readable si total all local inodes print-type", map[string]optv{
		"-x": word, "-t": word, "--exclude-type": word, "--type": word, "-B": sizeVal, "--block-size": sizeVal, "--output": dfCols}), pos: posAny},
	"du": {opts: opts("hsxackmb", "human-readable summarize one-file-system all total apparent-size", map[string]optv{
		"-d": digits, "--max-depth": digits}), pos: posAny},
	"ls":      {opts: opts("laAhdtrS1isR", "all almost-all human-readable directory reverse", nil), pos: posAny},
	"stat":    {opts: opts("Lft", "dereference file-system terse", nil), pos: posAny},
	"findmnt": {opts: opts("lnDJr", "list noheadings df json raw", map[string]optv{"-t": words, "--types": words, "-o": mntCols, "--output": mntCols}), pos: posAny},
	"lsblk": {opts: opts("fabdlnpJr", "fs all bytes nodeps list noheadings paths json raw", map[string]optv{
		"-o": blkCols, "--output": blkCols}), pos: posAny},
	"free":       {opts: opts("hmgkbtwl", "human si mega giga kilo bytes total wide lohi", nil)},
	"uptime":     {opts: opts("ps", "pretty since", nil)},
	"ps":         {opts: opts("e", "no-headers", map[string]optv{"-o": psCols, "--sort": psSort})},
	"ss":         {opts: opts("tulnpHsa46", "", nil)},
	"nvidia-smi": {opts: opts("qL", "", map[string]optv{"-i": nvID, "--query-gpu": nvQuery, "--query-compute-apps": nvQuery, "--format": nvFormat})},
	"cat":        {opts: opts("", "", nil), pos: posRead},
	"wc":         {opts: opts("lwcmL", "lines words bytes chars max-line-length", nil), pos: posRead},
	"head":       {opts: opts("", "", map[string]optv{"-n": digits, "-c": digits, "--lines": digits, "--bytes": digits}), pos: posRead},
	"tail":       {opts: opts("", "", map[string]optv{"-n": digits, "-c": digits, "--lines": digits, "--bytes": digits}), pos: posRead},
	"journalctl": {opts: opts("bk", "no-pager list-boots disk-usage", map[string]optv{
		"-u": unitVal, "--unit": unitVal, "-n": digits, "--lines": digits, "--since": whenVal, "--until": whenVal,
		"-p": prioVal, "--priority": prioVal, "-o": jFormat, "--output": jFormat})},
	"systemctl": {
		opts: opts("al", "no-pager plain all full no-legend", map[string]optv{
			"-t": words, "--type": words, "--state": words, "-n": digits, "--lines": digits, "-p": propVal, "--property": propVal}),
		verb: one("status", "show", "is-active", "is-failed", "is-enabled", "list-units", "list-timers"),
		pos:  posUnit,
		post: func(a []string) string {
			if a[0] != "show" {
				return ""
			}
			for _, x := range a[1:] {
				if strings.HasPrefix(x, "--property") || (strings.HasPrefix(x, "-") && !strings.HasPrefix(x, "--") && strings.Contains(x, "p")) {
					return ""
				}
			}
			return "show names its properties (-p), from the fixed list: a bare show prints the whole manager, Environment included"
		},
	},
	"btrfs": {btrfs: true},
}

// parseArgs checks args against one tool's option table, returning why they are refused or "".
func parseArgs(sp toolSpec, rc readCtx, args []string, enum []bool) string {
	i := 0
	if sp.verb != nil {
		if len(args) == 0 || strings.HasPrefix(args[0], "-") || !sp.verb(args[0]) {
			return "its first argument is one of the query verbs (status, show, is-active, is-failed, is-enabled, list-units, list-timers)"
		}
		i = 1
	}
	need := func(name string) (string, bool) {
		i++
		if i >= len(args) {
			return "", false
		}
		return args[i], true
	}
	for ; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-" || a == "--":
			return fmt.Sprintf("argument %q is not a read's", a)
		case strings.HasPrefix(a, "--"):
			name, val, has := strings.Cut(a, "=")
			v, ok := sp.opts[name]
			if !ok {
				return fmt.Sprintf("option %s is not one a read may use", name)
			}
			if v == nil {
				if has {
					return fmt.Sprintf("option %s takes no value", name)
				}
				continue
			}
			if !has {
				var got bool
				if val, got = need(name); !got {
					return fmt.Sprintf("option %s needs a value", name)
				}
			}
			if !v(val) {
				return fmt.Sprintf("option %s: value %q is not one a read may use", name, val)
			}
		case strings.HasPrefix(a, "-"):
			for j := 1; j < len(a); j++ {
				k := "-" + string(a[j])
				v, ok := sp.opts[k]
				if !ok {
					return fmt.Sprintf("option %s (in %s) is not one a read may use", k, a)
				}
				if v == nil {
					continue
				}
				val := a[j+1:]
				if val == "" {
					var got bool
					if val, got = need(k); !got {
						return fmt.Sprintf("option %s needs a value", k)
					}
				}
				if !v(val) {
					return fmt.Sprintf("option %s: value %q is not one a read may use", k, val)
				}
				break
			}
		default:
			if sp.pos == nil {
				return fmt.Sprintf("argument %q: this command takes no positional argument in a read", a)
			}
			if err := sp.pos(rc, a, i < len(enum) && enum[i]); err != nil {
				return err.Error()
			}
		}
	}
	if sp.post != nil {
		return sp.post(args)
	}
	return ""
}

// RecheckRead is asked at run time, before each read, with the argv about to run: it resolves the command and every
// path again and applies the directory, tool, option and path rules to what is on the disk now, so a link swapped
// in since the config loaded is refused. It needs no enum information: a path a read prints is never an enum value.
func (c *Config) RecheckRead(argv []string) error {
	if len(argv) == 0 || !strings.HasPrefix(argv[0], "/") || filepath.Clean(argv[0]) != argv[0] {
		return fmt.Errorf("argv[0]: a clean absolute path")
	}
	base, tool, real, err := resolveReadTool(argv[0])
	if err != nil {
		return err
	}
	for _, n := range []string{filepath.Base(argv[0]), filepath.Base(real)} {
		if why := forbiddenCommand(n); why != "" {
			return fmt.Errorf("argv[0] %q is %s", argv[0], why)
		}
	}
	for _, x := range argv[1:] {
		if why := forbiddenElement(x); why != "" {
			return fmt.Errorf("argument %q: a read runs no %s", x, why)
		}
	}
	why := ""
	if tool.btrfs {
		why = checkBtrfs(argv[1:])
	} else {
		why = parseArgs(tool, c.rc, argv[1:], nil)
	}
	if why != "" {
		return fmt.Errorf("%s: %s", base, why)
	}
	return nil
}

// optBanned is btrfs's check: a long option, or one a GNU parser would expand to it, or a short one in a cluster.
func optBanned(arg string, long []string, shorts string) bool {
	switch {
	case strings.HasPrefix(arg, "--"):
		name, _, _ := strings.Cut(arg, "=")
		for _, b := range long {
			if name == b || (len(name) >= 3 && strings.HasPrefix(b, name)) {
				return true
			}
		}
	case strings.HasPrefix(arg, "-") && len(arg) > 1:
		return strings.ContainsAny(arg[1:], shorts)
	}
	return false
}

func checkBtrfs(a []string) string {
	if len(a) < 2 {
		return "it takes a group and a verb"
	}
	ok := map[string]bool{"filesystem du": true, "filesystem df": true, "filesystem usage": true, "filesystem show": true,
		"subvolume list": true, "subvolume show": true, "qgroup show": true, "device stats": true}
	if !ok[a[0]+" "+a[1]] {
		return "its group and verb are one of filesystem du|df|usage|show, subvolume list|show, qgroup show, device stats"
	}
	if a[0] == "device" {
		for _, x := range a[2:] {
			if optBanned(x, []string{"--reset"}, "z") {
				return "device stats never resets"
			}
		}
	}
	return ""
}

// maxCombos bounds how many argvs one action's enum values expand to.
const maxCombos = 4096

// checkReadArgv applies the tool's rules to every argv the action can run: each enum value in the position it
// fills.
func checkReadArgv(a Action, rc readCtx) error {
	base, tool, _, err := resolveReadTool(a.Argv[0])
	if err != nil {
		return err
	}
	var slots []int
	n := 1
	for i, el := range a.Argv {
		m := placeRe.FindStringSubmatch(el)
		if m == nil {
			continue
		}
		p, ok := a.Params[m[1]]
		if !ok || p.Kind != "enum" || len(p.Values) == 0 {
			continue // refused where parameters are checked
		}
		slots = append(slots, i)
		if n *= len(p.Values); n > maxCombos {
			return fmt.Errorf("the enum values expand to more than %d argvs", maxCombos)
		}
	}
	argv := append([]string(nil), a.Argv...)
	isEnum := make([]bool, len(argv))
	var walk func(k int) error
	walk = func(k int) error {
		if k < len(slots) {
			m := placeRe.FindStringSubmatch(a.Argv[slots[k]])
			isEnum[slots[k]] = true
			for _, v := range a.Params[m[1]].Values {
				argv[slots[k]] = v
				if err := walk(k + 1); err != nil {
					return err
				}
			}
			return nil
		}
		args := argv[1:]
		for _, x := range args {
			if why := forbiddenElement(x); why != "" {
				return fmt.Errorf("argument %q: a read runs no %s", x, why)
			}
		}
		why := ""
		if tool.btrfs {
			why = checkBtrfs(args)
		} else {
			why = parseArgs(tool, rc, args, isEnum[1:])
		}
		if why != "" {
			return fmt.Errorf("%s: %s (argv %q)", base, why, strings.Join(argv, " "))
		}
		return nil
	}
	return walk(0)
}
