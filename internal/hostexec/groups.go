package hostexec

import (
	"fmt"
	"os"
	"os/user"
	"runtime"
	"sort"
	"strconv"
)

// rootGroups are, per OS, the groups whose members are root on the host: a container engine's socket (docker, lxd,
// incus-admin, libvirt), sudo and wheel by definition, raw devices (disk, kvm), root's own group.
var rootGroups = map[string]map[string]bool{
	"linux":  {"docker": true, "wheel": true, "sudo": true, "lxd": true, "incus-admin": true, "libvirt": true, "kvm": true, "disk": true, "root": true},
	"darwin": {"admin": true, "wheel": true},
}

// ReadsBlockedReason is why this process may run no read, or "": it runs as root, as a user other than the config's,
// or in a root-equivalent group, or its groups cannot be read. It looks at the process itself (euid, egid and
// os.Getgroups), not at what the user database says. A process's groups are fixed when it starts, so asking before
// every read guards against a process whose identity differs from what the config says, not against a group
// change: a group added to or removed from the user takes effect at the agent's next restart, not at the next read.
// Writes are unaffected: they are approved plans whose commands the config fixes.
func ReadsBlockedReason(cfgUser string) string {
	gids, err := os.Getgroups()
	if err != nil {
		return "the agent's own groups could not be read: " + err.Error()
	}
	gids = append(gids, os.Getegid())
	ids := make([]string, 0, len(gids))
	for _, g := range gids {
		ids = append(ids, strconv.Itoa(g))
	}
	name := ""
	if u, err := user.LookupId(strconv.Itoa(os.Geteuid())); err == nil {
		name = u.Username
	}
	return blockedReason(runtime.GOOS, os.Geteuid(), name, cfgUser, ids, func(id string) (string, error) {
		g, err := user.LookupGroupId(id)
		if err != nil {
			return "", err
		}
		return g.Name, nil
	})
}

func blockedReason(goos string, euid int, username, cfgUser string, gids []string, groupName func(string) (string, error)) string {
	switch {
	case euid == 0:
		return "the agent runs as root"
	case username == "" || username != cfgUser:
		return fmt.Sprintf("the agent runs as %q, not the config's user %q", username, cfgUser)
	}
	var found []string
	seen := map[string]bool{}
	for _, id := range gids {
		n, err := groupName(id)
		if err != nil {
			return fmt.Sprintf("group %s of the agent's process has no name: %v", id, err)
		}
		if rootGroups[goos][n] && !seen[n] {
			seen[n] = true
			found = append(found, n)
		}
	}
	sort.Strings(found)
	if len(found) > 0 {
		return fmt.Sprintf("the agent's process is in %v, which is root-equivalent", found)
	}
	if rootGroups[goos] == nil {
		return "no list of root-equivalent groups for " + goos
	}
	return ""
}
