package hostcfg

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// What a read may run: the commands below, each with the arguments it may take, and nothing else. A name denylist
// loses to the next launcher or writer nobody listed (timeout, nice, sort -o, sed w); a list of what a read may be
// does not. The rules are checked on the argv with each enum value in the position it fills.
//
// An option is refused by its name, by any unambiguous GNU abbreviation of it (--fo for --follow) and, for a
// short option, inside a cluster (-fn5).
type readTool struct {
	args        func(args []string) string // why these arguments are refused, or ""
	longBanned  []string
	shortBanned string
}

var (
	interpRe = regexp.MustCompile(`^(python|perl|ruby|node|php|lua)[0-9.]*$`)

	noFollow = readTool{longBanned: []string{"--follow"}, shortBanned: "fF"}

	readTools = map[string]readTool{
		"df": {}, "du": {}, "ls": {}, "stat": {}, "findmnt": {}, "lsblk": {}, "free": {}, "uptime": {}, "ps": {}, "ss": {},
		"nvidia-smi": {}, "cat": {}, "wc": {},
		"head": noFollow,
		"tail": noFollow,
		"systemctl": {
			args: func(a []string) string {
				if len(a) == 0 || !set("status", "show", "is-active", "is-failed", "is-enabled", "list-units", "list-timers")[a[0]] {
					return "its first argument is one of status, show, is-active, is-failed, is-enabled, list-units, list-timers"
				}
				return ""
			},
			// -H and -M run the query on another host or machine
			longBanned: []string{"--host", "--machine"}, shortBanned: "HM",
		},
		"journalctl": {
			longBanned: []string{"--vacuum-size", "--vacuum-time", "--vacuum-files", "--rotate", "--flush", "--sync", "--relinquish-var",
				"--smart-relinquish-var", "--setup-keys", "--update-catalog", "--follow", "--machine"},
			shortBanned: "fM",
		},
		"btrfs": {
			args: func(a []string) string {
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
			},
		},
	}
)

// optBanned reports whether arg is one of the long options, an abbreviation GNU option parsing would resolve to
// one of them (three characters or more), a "--vacuum*" option, or a short option clusters hold one of shorts.
func optBanned(arg string, long []string, shorts string) bool {
	switch {
	case strings.HasPrefix(arg, "--"):
		name, _, _ := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "--vacuum") && len(name) > 2 {
			return true
		}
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

// maxCombos bounds how many argvs one action's enum values expand to.
const maxCombos = 4096

// checkReadArgv applies the tool's rules to every argv the action can run: each enum value in the position it
// fills. real is the resolved path of argv[0].
func checkReadArgv(a Action, real string) error {
	base := strings.ToLower(filepath.Base(real))
	tool, ok := readTools[base]
	if !ok {
		return fmt.Errorf("argv[0] %q: a read runs one of df, du, ls, stat, findmnt, lsblk, free, uptime, ps, ss, nvidia-smi, cat, head, tail, wc, systemctl, journalctl, btrfs", base)
	}
	// the placeholders in argv, with their values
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
	var walk func(k int) error
	walk = func(k int) error {
		if k < len(slots) {
			m := placeRe.FindStringSubmatch(a.Argv[slots[k]])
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
			if optBanned(x, tool.longBanned, tool.shortBanned) {
				return fmt.Errorf("argument %q: %s takes no such option in a read", x, base)
			}
		}
		if tool.args != nil {
			if why := tool.args(args); why != "" {
				return fmt.Errorf("%s: %s (argv %q)", base, why, strings.Join(argv, " "))
			}
		}
		return nil
	}
	return walk(0)
}
