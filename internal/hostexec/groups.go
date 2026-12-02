package hostexec

import (
	"fmt"
	"os/user"
	"sort"
)

// rootGroups are the groups whose members are root on the host: a container engine's socket (docker, lxd),
// sudo and wheel by definition, raw block devices (disk).
var rootGroups = map[string]bool{"docker": true, "wheel": true, "sudo": true, "lxd": true, "disk": true}

// RootEquivalent names the root-equivalent groups the current user belongs to. An error means the groups could not
// be read: the caller treats that as a reason to run no reads, never as clear.
func RootEquivalent() ([]string, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	return rootEquivalentOf(ids, func(id string) (string, error) {
		g, err := user.LookupGroupId(id)
		if err != nil {
			return "", err
		}
		return g.Name, nil
	})
}

func rootEquivalentOf(ids []string, name func(string) (string, error)) ([]string, error) {
	var found []string
	for _, id := range ids {
		n, err := name(id)
		if err != nil {
			return nil, fmt.Errorf("group %s: %w", id, err)
		}
		if rootGroups[n] {
			found = append(found, n)
		}
	}
	sort.Strings(found)
	return found, nil
}

// ReadsBlockedReason is why an agent whose config enables reads must run none, or "": its own user is in a
// root-equivalent group, or its groups cannot be read. Writes are unaffected: they are plans, approved, and
// their commands are the config's.
func ReadsBlockedReason() string {
	groups, err := RootEquivalent()
	switch {
	case err != nil:
		return "the agent's own groups could not be read: " + err.Error()
	case len(groups) > 0:
		return fmt.Sprintf("the agent's user is in %v, which is root-equivalent", groups)
	}
	return ""
}
