package hostcfg

import (
	"strings"
	"testing"
)

func enumOf(vals string) string { return `{"x": {"kind": "enum", "values": ` + vals + `}}` }

// A read's command is one of a short list of read tools, each with the arguments it may take; a launcher or a
// writer that the first denylist did not name is refused for not being on the list.
func TestReadToolAllowlist(t *testing.T) {
	d := t.TempDir()
	f := func(s string) []string { return strings.Fields(s) }
	cmd := func(name, args string) []string { return append([]string{bin(t, d, name)}, f(args)...) }
	refused := map[string]struct {
		argv   []string
		params string
	}{
		"timeout over a shell":       {cmd("timeout", "5 /bin/sh /etc/x"), `{}`},
		"timeout over an enum shell": {cmd("timeout", "5 {x}"), enumOf(`["/bin/sh"]`)},
		"nice":                       {cmd("nice", "/bin/sh /etc/x"), `{}`},
		"nohup":                      {cmd("nohup", "/bin/sh /etc/x"), `{}`},
		"stdbuf":                     {cmd("stdbuf", "-o0 /bin/sh /etc/x"), `{}`},
		"flock":                      {cmd("flock", "/run/x /bin/sh"), `{}`},
		"sort -o writes":             {cmd("sort", "-o /etc/passwd /etc/passwd"), `{}`},
		"sed w writes":               {cmd("sed", "w/etc/x /etc/y"), `{}`},
		"tee writes":                 {cmd("tee", "/etc/x"), `{}`},
		"cat of an enum shell":       {cmd("cat", "{x}"), enumOf(`["/bin/sh"]`)},
		"cat of an enum sudo path":   {cmd("cat", "{x}"), enumOf(`["/usr/bin/SUDO"]`)},
		"a shell as a literal":       {cmd("ls", "/bin/bash"), `{}`},
		"tail -f":                    {cmd("tail", "-f /var/log/x"), `{}`},
		"tail --follow":              {cmd("tail", "--follow /var/log/x"), `{}`},
		"tail --follow=name":         {cmd("tail", "--follow=name /var/log/x"), `{}`},
		"tail an abbreviation":       {cmd("tail", "--fo /var/log/x"), `{}`},
		"tail -F":                    {cmd("tail", "-F /var/log/x"), `{}`},
		"tail a cluster with f":      {cmd("tail", "-fn5 /var/log/x"), `{}`},
		"head -f":                    {cmd("head", "-f /var/log/x"), `{}`},
		"systemctl restart":          {cmd("systemctl", "restart x.service"), `{}`},
		"systemctl option first":     {cmd("systemctl", "--user status"), `{}`},
		"systemctl -H":               {cmd("systemctl", "status -H x"), `{}`},
		"systemctl --host":           {cmd("systemctl", "status --host=x"), `{}`},
		"systemctl -M":               {cmd("systemctl", "status -M x"), `{}`},
		"systemctl with no argument": {cmd("systemctl", ""), `{}`},
		"systemctl enum verb":        {cmd("systemctl", "{x}"), enumOf(`["status", "stop"]`)},
		"journalctl vacuum size":     {cmd("journalctl", "--vacuum-size=1G"), `{}`},
		"journalctl vacuum time":     {cmd("journalctl", "--vacuum-time=1s"), `{}`},
		"journalctl vacuum files":    {cmd("journalctl", "--vacuum-files=1"), `{}`},
		"journalctl vacuum abbrev":   {cmd("journalctl", "--vac"), `{}`},
		"journalctl --rotate":        {cmd("journalctl", "--rotate"), `{}`},
		"journalctl rotate abbrev":   {cmd("journalctl", "--rot"), `{}`},
		"journalctl --flush":         {cmd("journalctl", "--flush"), `{}`},
		"journalctl --sync":          {cmd("journalctl", "--sync"), `{}`},
		"journalctl relinquish":      {cmd("journalctl", "--relinquish-var"), `{}`},
		"journalctl smart":           {cmd("journalctl", "--smart-relinquish-var"), `{}`},
		"journalctl setup-keys":      {cmd("journalctl", "--setup-keys"), `{}`},
		"journalctl update-catalog":  {cmd("journalctl", "--update-catalog"), `{}`},
		"journalctl -f":              {cmd("journalctl", "-f"), `{}`},
		"journalctl -fu":             {cmd("journalctl", "-fu x"), `{}`},
		"journalctl --follow":        {cmd("journalctl", "--follow"), `{}`},
		"journalctl -M":              {cmd("journalctl", "-M x"), `{}`},
		"btrfs resize":               {cmd("btrfs", "filesystem resize max /srv"), `{}`},
		"btrfs subvolume delete":     {cmd("btrfs", "subvolume delete /srv/x"), `{}`},
		"btrfs device stats -z":      {cmd("btrfs", "device stats -z /srv"), `{}`},
		"btrfs device stats --reset": {cmd("btrfs", "device stats --reset /srv"), `{}`},
		"btrfs device stats abbrev":  {cmd("btrfs", "device stats --res /srv"), `{}`},
		"btrfs device stats cluster": {cmd("btrfs", "device stats -cz /srv"), `{}`},
		"btrfs qgroup destroy":       {cmd("btrfs", "qgroup destroy 0/1 /srv"), `{}`},
		"btrfs scrub":                {cmd("btrfs", "scrub start /srv"), `{}`},
		"btrfs one argument":         {cmd("btrfs", "filesystem"), `{}`},
		"btrfs enum verb":            {cmd("btrfs", "filesystem {x} /srv"), enumOf(`["du", "resize"]`)},
		"btrfs enum group":           {cmd("btrfs", "{x} df /srv"), enumOf(`["filesystem", "balance"]`)},
		"a tool not on the list":     {cmd("curl", "http://x/"), `{}`},
		"a tool named like a listed": {cmd("df2", "-h"), `{}`},
	}
	for what, tc := range refused {
		if err := readBy(t, tc.argv, tc.params); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	accepted := map[string]struct {
		argv   []string
		params string
	}{
		"df":                 {cmd("df", "-h"), `{}`},
		"du":                 {cmd("du", "-sh {x}"), enumOf(`["/var", "/srv"]`)},
		"ls":                 {cmd("ls", "-la /var"), `{}`},
		"stat":               {cmd("stat", "/etc/hostname"), `{}`},
		"findmnt":            {cmd("findmnt", ""), `{}`},
		"lsblk":              {cmd("lsblk", "-f"), `{}`},
		"free":               {cmd("free", "-m"), `{}`},
		"uptime":             {cmd("uptime", ""), `{}`},
		"ps":                 {cmd("ps", "-e -o pid,comm"), `{}`},
		"ss":                 {cmd("ss", "-ltn"), `{}`},
		"nvidia-smi":         {cmd("nvidia-smi", ""), `{}`},
		"cat":                {cmd("cat", "/proc/meminfo"), `{}`},
		"head":               {cmd("head", "-n 5 /var/log/x"), `{}`},
		"tail":               {cmd("tail", "-n 20 /var/log/x"), `{}`},
		"wc":                 {cmd("wc", "-l /var/log/x"), `{}`},
		"systemctl status":   {cmd("systemctl", "status {x}"), enumOf(`["a.service", "b.service"]`)},
		"systemctl verbs":    {cmd("systemctl", "{x} --no-pager"), enumOf(`["status", "show", "is-active", "is-failed", "is-enabled", "list-units", "list-timers"]`)},
		"a verb's own value": {cmd("systemctl", "status {x}"), enumOf(`["status", "restart"]`)},
		"journalctl":         {cmd("journalctl", "-u {x} -n 50 --no-pager"), enumOf(`["a.service"]`)},
		"btrfs du":           {cmd("btrfs", "filesystem du -s /srv"), `{}`},
		"btrfs verbs":        {cmd("btrfs", "filesystem {x} /srv"), enumOf(`["du", "df", "usage", "show"]`)},
		"btrfs subvolume":    {cmd("btrfs", "subvolume list /srv"), `{}`},
		"btrfs qgroup":       {cmd("btrfs", "qgroup show /srv"), `{}`},
		"btrfs device":       {cmd("btrfs", "device stats /srv"), `{}`},
	}
	for what, tc := range accepted {
		if err := readBy(t, tc.argv, tc.params); err != nil {
			t.Errorf("%s: refused: %v", what, err)
		}
	}
}
