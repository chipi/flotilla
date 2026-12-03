package hostcfg

import (
	"os"
	"strings"
	"testing"
)

func load(t *testing.T) *Config {
	t.Helper()
	c, err := Load("testdata/host-01.json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGoodConfig(t *testing.T) {
	c := load(t)
	if c.Host != "host-01" || len(c.Keys()) != 1 || len(c.Actions) != 4 {
		t.Fatalf("config %+v", c)
	}
}

// The Slack connector section (G9): two absolute token files and a channel id, or it is refused.
func TestSlackSection(t *testing.T) {
	good, _ := os.ReadFile("testdata/host-01.json")
	with := func(slack string) string {
		return strings.Replace(string(good), `"host": "host-01",`, `"host": "host-01", "slack": `+slack+`,`, 1)
	}
	c, err := Parse([]byte(with(`{"bot_token_file": "/etc/flotilla-host/slack-bot.token", "app_token_file": "/etc/flotilla-host/slack-app.token", "channel": "C0123456789"}`)))
	if err != nil || c.Slack == nil || c.Slack.Channel != "C0123456789" {
		t.Fatalf("a good slack section: %+v %v", c, err)
	}
	for what, s := range map[string]string{
		"a relative token file": `{"bot_token_file": "slack-bot.token", "app_token_file": "/a", "channel": "C0123456789"}`,
		"one file for both":     `{"bot_token_file": "/a", "app_token_file": "/a", "channel": "C0123456789"}`,
		"a channel name":        `{"bot_token_file": "/a", "app_token_file": "/b", "channel": "#flotilla"}`,
		"a token in the config": `{"bot_token_file": "/a", "app_token_file": "/b", "channel": "C0123456789", "bot_token": "xoxb-1"}`,
	} {
		if _, err := Parse([]byte(with(s))); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}

// The sudoers lines: one per privileged action and enum value, the run-as user, "" for a command with
// no arguments (alone it would allow any), nothing for an unprivileged action.
func TestSudoers(t *testing.T) {
	s, err := load(t).Sudoers()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"_flotilla ALL=(root) NOPASSWD: /bin/launchctl kickstart system/com.example.db-backup  # backup.rerun",
		"_flotilla ALL=(_dockerhost) NOPASSWD: /usr/local/bin/docker restart grafana  # container.restart",
		"_flotilla ALL=(_dockerhost) NOPASSWD: /usr/local/bin/docker restart victoriametrics  # container.restart",
		`_flotilla ALL=(root) NOPASSWD: /usr/bin/uptime ""  # host.uptime`,
	}
	for _, w := range want {
		if !strings.Contains(s, w+"\n") {
			t.Errorf("sudoers lacks %q:\n%s", w, s)
		}
	}
	if strings.Contains(s, "tail") {
		t.Errorf("an unprivileged action reached sudoers:\n%s", s)
	}
	if n := strings.Count(s, "NOPASSWD"); n != len(want) {
		t.Errorf("%d sudoers lines, want %d", n, len(want))
	}
	if strings.ContainsAny(strings.ReplaceAll(s, `""`, ""), "*?[]!\\") {
		t.Errorf("a wildcard or escape in sudoers:\n%s", s)
	}
}

func TestArgv(t *testing.T) {
	c := load(t)
	got, err := c.Argv("container.restart", map[string]string{"host": "host-01", "name": "grafana"})
	if err != nil || strings.Join(got, " ") != "/usr/bin/sudo -n -u _dockerhost /usr/local/bin/docker restart grafana" {
		t.Fatalf("argv %v %v", got, err)
	}
	got, err = c.Argv("logs.tail", map[string]string{"host": "host-01", "file": "/tmp/com.example.db-backup.log"})
	if err != nil || got[3] != "/tmp/com.example.db-backup.log" {
		t.Fatalf("pattern argv %v %v", got, err)
	}
	for name, c2 := range map[string]struct {
		action string
		params map[string]string
	}{
		"not allowed here":         {"rm.everything", map[string]string{"host": "host-01"}},
		"another host":             {"backup.rerun", map[string]string{"host": "model-host"}},
		"a missing parameter":      {"container.restart", map[string]string{"host": "host-01"}},
		"an extra parameter":       {"backup.rerun", map[string]string{"host": "host-01", "force": "1"}},
		"an enum value not listed": {"container.restart", map[string]string{"host": "host-01", "name": "postgres"}},
		"an enum value smuggled":   {"container.restart", map[string]string{"host": "host-01", "name": "grafana victoriametrics"}},
		"a pattern not matched":    {"logs.tail", map[string]string{"host": "host-01", "file": "/etc/sudoers"}},
		"a pattern partly matched": {"logs.tail", map[string]string{"host": "host-01", "file": "/tmp/com.example.x.log/../../etc/passwd"}},
	} {
		if _, err := c.Argv(c2.action, c2.params); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every rule of ADR-0006 §5 the config enforces, one bad config each.
func TestBadConfigs(t *testing.T) {
	good, _ := os.ReadFile("testdata/host-01.json")
	for name, c := range map[string]struct{ from, to string }{
		"root as the user":            {`"user": "_flotilla"`, `"user": "root"`},
		"no ceiling":                  {`"ceiling": "propose"`, `"ceiling": "max"`},
		"a bad key":                   {`"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`, `"short"`},
		"three keys":                  {`"signing_keys": {"k1"`, `"signing_keys": {"k2": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", "k3": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", "k1"`},
		"a relative command":          {`"/usr/bin/tail"`, `"tail"`},
		"sudo without -n":             {`"/usr/bin/sudo", "-n", "/bin/launchctl"`, `"/usr/bin/sudo", "/bin/launchctl"`},
		"sudo with another option":    {`"/usr/bin/sudo", "-n", "/bin/launchctl"`, `"/usr/bin/sudo", "-n", "-E", "/bin/launchctl"`},
		"sudo with -E, not -n":        {`"/usr/bin/sudo", "-n", "/bin/launchctl"`, `"/usr/bin/sudo", "-E", "/bin/launchctl"`},
		"a relative command via sudo": {`"-n", "/bin/launchctl"`, `"-n", "launchctl"`},
		"a wildcard, privileged":      {`"system/com.example.db-backup"`, `"system/com.example.*"`},
		"a space, privileged":         {`"kickstart"`, `"kickstart -k"`},
		"a separator, privileged":     {`"kickstart"`, `"kickstart,print"`},
		"a pattern, privileged":       {`"name": {"kind": "enum", "values": ["grafana", "victoriametrics"]}`, `"name": {"kind": "pattern", "pattern": "[a-z]+"}`},
		"an enum value with a glob":   {`"values": ["grafana", "victoriametrics"]`, `"values": ["grafana", "victoria*"]`},
		"a partial placeholder":       {`"{file}"`, `"--file={file}"`},
		"an undeclared placeholder":   {`"{file}"`, `"{path}"`},
		"a declared, unused param":    {`"{file}"`, `"/tmp/x"`},
		"this_host substituted":       {`"restart", "{name}"`, `"restart", "{host}"`},
		"a bad pattern":               {`"/tmp/com\\.example\\.[a-z-]+\\.log"`, `"(["`},
		"no rate limit":               {`"per_hour": 1,`, `"per_hour": 0,`},
		"no timeout":                  {`"timeout": "30m"`, `"timeout": "0s"`},
		"an unknown field":            {`"per_hour": 1,`, `"per_hour": 1, "shell": true,`},
		"an unknown precondition":     {`{"kind": "launchd_not_running", "args": {"label": "system/com.example.db-backup"}}`, `{"kind": "file_absent"}`},
		"a precondition missing args": {`"args": {"label": "system/com.example.db-backup"}`, `"args": {"name": "system/com.example.db-backup"}`},
		"a precondition, extra args":  {`"args": {"label": "system/com.example.db-backup"}`, `"args": {"label": "system/com.example.db-backup", "x": "y"}`},
	} {
		body := strings.Replace(string(good), c.from, c.to, 1)
		if body == string(good) {
			t.Fatalf("%s: the test's edit did not apply", name)
		}
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// With SUDOERS_OUT set, writes the fixture's sudoers there, for `visudo -c -f` in a container (the e2e,
// and by hand: the generator's output must be one sudo accepts).
func TestWriteSudoers(t *testing.T) {
	out := os.Getenv("SUDOERS_OUT")
	if out == "" {
		t.Skip("SUDOERS_OUT not set")
	}
	s, err := load(t).Sudoers()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A host's installed config may still say ceiling "shadow", the lowest level's old name: it loads as record.
func TestCeilingShadowIsTheOldNameOfRecord(t *testing.T) {
	good, _ := os.ReadFile("testdata/host-01.json")
	for _, name := range []string{"shadow", "record"} {
		c, err := Parse([]byte(strings.Replace(string(good), `"ceiling": "propose"`, `"ceiling": "`+name+`"`, 1)))
		if err != nil || c.Ceiling != "record" {
			t.Errorf("ceiling %q: %v, got %+v", name, err, c)
		}
	}
}

func TestTheUpdaterLineAllowsOnlyUpdateOnTheInstalledBinary(t *testing.T) {
	c := load(t)
	s, err := c.UpdaterSudoers("/usr/local/libexec/flotilla-host/flotilla-host")
	if err != nil {
		t.Fatal(err)
	}
	want := c.User + " ALL=(root) NOPASSWD: /usr/local/libexec/flotilla-host/flotilla-host update  # the self-update\n"
	if s != want {
		t.Errorf("got %q, want %q", s, want)
	}
	for _, bad := range []string{"flotilla-host", "/opt/x y", "/opt/*", "/opt/a,b", ""} {
		if _, err := c.UpdaterSudoers(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
