package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const baseConfig = `listen: 127.0.0.1:8484
specs_dir: /s
state_dir: /v
callers_file: /c
environment: test
`

func load(t *testing.T, extra string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "flotillad.yaml")
	if err := os.WriteFile(p, []byte(baseConfig+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadConfig(p)
}

// The guardrails' numbers (RFC-0004 §5.3): a config without a limits block keeps the policy's defaults (10 executions an hour platform-wide,
// 3 a host); a block sets only the numbers it names; a negative or misspelt one is refused.
func TestLimitsConfig(t *testing.T) {
	c, err := load(t, "")
	if err != nil || c.Limits.WithDefaults().PlatformPerHour != 10 || c.Limits.WithDefaults().HostPerHour != 3 {
		t.Fatalf("unset keeps the defaults: %+v %v", c, err)
	}
	c, err = load(t, "limits:\n  platform_per_hour: 12\n")
	if err != nil || c.Limits.WithDefaults().PlatformPerHour != 12 || c.Limits.WithDefaults().HostPerHour != 3 {
		t.Fatalf("a named number is set, the rest stay: %+v %v", c, err)
	}
	if _, err := load(t, "limits:\n  platform_per_hour: -1\n"); err == nil || !strings.Contains(err.Error(), "limits platform_per_hour") {
		t.Fatalf("a negative number is refused: %v", err)
	}
	if _, err := load(t, "limits:\n  platform_an_hour: 12\n"); err == nil {
		t.Fatal("a misspelt key is refused")
	}
}

func TestCaseTimersConfig(t *testing.T) {
	c, err := load(t, "case_timers: {detected_alert: 45m, handed_over_escalate: 36h}\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.CaseTimers.DetectedAlert != 45*time.Minute || c.CaseTimers.HandedOverEscalate != 36*time.Hour {
		t.Fatalf("case_timers: %+v", c.CaseTimers)
	}
	if c, err := load(t, ""); err != nil || c.CaseTimers.DetectedAlert != 0 {
		t.Fatalf("unset (the defaults apply in casetimer): %+v %v", c, err)
	}
	if _, err := load(t, "case_timers: {detected_alert: -5m}\n"); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("a negative limit: %v", err)
	}
}

// ADR-0023: the watching notice schedule and its acknowledge snooze.
func TestWatchTimersConfig(t *testing.T) {
	c, err := load(t, "case_timers: {watch_notify: [2h, 12h], watch_ack_snooze: 6h}\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.CaseTimers.WatchNotify) != 2 || c.CaseTimers.WatchNotify[1] != 12*time.Hour || c.CaseTimers.WatchAckSnooze != 6*time.Hour {
		t.Fatalf("case_timers: %+v", c.CaseTimers)
	}
	for _, bad := range []string{"{watch_notify: [24h, 4h]}", "{watch_notify: [0s]}", "{watch_ack_snooze: -1h}"} {
		if _, err := load(t, "case_timers: "+bad+"\n"); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// G9 and G11: the slack section needs the host endpoint, the pins and the UI's address; brief_at is HH:MM.
func TestSlackAndBriefConfig(t *testing.T) {
	hosts := "hosts: {listen: ':8487', ca_dir: /ca, server_names: [f]}\n"
	good := "slack: {connector_host: host-01, team_id: T0001, ui_url: 'https://f', users: {U0OPER1: ada}, daily_cap: 5}\n"
	c, err := load(t, hosts+good+"brief_at: '06:30'\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Slack.Users["U0OPER1"] != "ada" || c.Slack.Cap() != 5 || c.BriefAt != "06:30" {
		t.Fatalf("parsed: %+v %q", c.Slack, c.BriefAt)
	}
	for what, extra := range map[string]string{
		"slack without hosts":   good,
		"no pinned user":        hosts + "slack: {connector_host: host-01, team_id: T0001, ui_url: 'https://f'}\n",
		"a user id that is not": hosts + "slack: {connector_host: host-01, team_id: T0001, ui_url: 'https://f', users: {ada: ada}}\n",
		"a cap over 100":        hosts + "slack: {connector_host: host-01, team_id: T0001, ui_url: 'https://f', users: {U0OPER1: ada}, daily_cap: 500}\n",
		"brief_at not HH:MM":    "brief_at: 7am\n",
		"no connector host":     hosts + "slack: {team_id: T0001, ui_url: 'https://f', users: {U0OPER1: ada}}\n",
	} {
		if _, err := load(t, extra); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	if _, err := load(t, "case_timers: {detected_alrt: 5m}\n"); err == nil {
		t.Fatal("a misspelled key was accepted")
	}
}

// RFC-0011: a remote worker is an identity w-<worker>-<node> and needs the host endpoint; never both a
// url and remote; one identity per worker.
func TestRemoteWorkersConfig(t *testing.T) {
	hosts := "hosts: {listen: ':8487', ca_dir: /ca, server_names: [f]}\n"
	c, err := load(t, hosts+"workers:\n  bugfix: {remote: w-bugfix-worker-host}\n  ops: {url: 'http://o:8081', token_file: /t}\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Workers["bugfix"].Remote != "w-bugfix-worker-host" || c.Workers["ops"].URL == "" {
		t.Fatalf("parsed: %+v", c.Workers)
	}
	for what, extra := range map[string]string{
		"remote without hosts": "workers:\n  bugfix: {remote: w-bugfix-worker-host}\n",
		"not a w- identity":    hosts + "workers:\n  bugfix: {remote: worker-host}\n",
		"remote and a url":     hosts + "workers:\n  bugfix: {remote: w-bugfix-worker-host, url: 'http://b:8081'}\n",
		"one identity twice":   hosts + "workers:\n  a: {remote: w-a-worker-host}\n  b: {remote: w-a-worker-host}\n",
		"neither":              "workers:\n  bugfix: {}\n",
	} {
		if _, err := load(t, extra); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}

// routine_actions.max_autonomy: propose (the default, so deploying the option changes no decision) or auto; -check says which.
func TestRoutineActionsConfig(t *testing.T) {
	for extra, want := range map[string]string{"": "propose", "routine_actions: {}\n": "propose", "routine_actions: {max_autonomy: propose}\n": "propose",
		"routine_actions: {max_autonomy: auto}\n": "auto"} {
		c, err := load(t, extra)
		if err != nil || c.RoutineActions.MaxAutonomy != want {
			t.Errorf("%q: max_autonomy %q %v, want %q", extra, c.RoutineActions.MaxAutonomy, err, want)
			continue
		}
		if line := routineActionsLine(c); !strings.Contains(line, "max autonomy "+want) {
			t.Errorf("%q: -check says %q", extra, line)
		}
	}
	for _, bad := range []string{"routine_actions: {max_autonomy: record}\n", "routine_actions: {max_autonomy: Auto}\n", "routine_actions: {max_autonomy: yes}\n",
		"routine_actions: {max: auto}\n"} {
		if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "routine_actions") && !strings.Contains(err.Error(), "max") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// run_tokens: accept (the default) or required.
func TestRunTokensConfig(t *testing.T) {
	for extra, want := range map[string]string{"": RunTokensRequired, "run_tokens: accept\n": RunTokensAccept, "run_tokens: required\n": RunTokensRequired} {
		c, err := load(t, extra)
		if err != nil || c.RunTokens != want {
			t.Errorf("%q: run_tokens %q %v, want %q", extra, c.RunTokens, err, want)
		}
	}
	for _, bad := range []string{"run_tokens: optional\n", "run_tokens: true\n", "run_tokens: Required\n"} {
		if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "run_tokens") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// intermittent marks a remote worker's link as one that drops whenever its machine sleeps: its not_connected raises no host alert. Only a
// remote worker has a link to mark.
func TestIntermittentWorkerConfig(t *testing.T) {
	hosts := "hosts: {listen: ':8487', ca_dir: /ca, server_names: [f]}\n"
	c, err := load(t, hosts+"workers:\n  bugfix: {remote: w-bugfix-worker-host, intermittent: true}\n  ops: {remote: w-ops-server}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Workers["bugfix"].Intermittent || c.Workers["ops"].Intermittent {
		t.Fatalf("parsed: %+v", c.Workers)
	}
	if _, err := load(t, "workers:\n  ops: {url: 'http://o:8081', token_file: /t, intermittent: true}\n"); err == nil || !strings.Contains(err.Error(), "intermittent") {
		t.Fatalf("intermittent on a local worker: %v", err)
	}
	cfg := &Config{Workers: map[string]WorkerConfig{"bugfix": {Remote: "w-bugfix-worker-host", Intermittent: true}, "ops": {Remote: "w-ops-server"}}}
	lines := strings.Join(workerCapLines(context.Background(), cfg, nil), "\n")
	if !strings.Contains(lines, "worker bugfix: remote, intermittent (not_connected raises no host alert)") || strings.Contains(lines, "worker ops: remote, intermittent") {
		t.Fatalf("-check:\n%s", lines)
	}
}

// RFC-0018 §10: the scheduled read's interval (1h), the window a read counts for (24h), how long an intermittent host may stay offline
// (7d) and which hosts are intermittent. The interval cannot exceed the window, or a host would be read too seldom to ever pass.
func TestHostReadConfig(t *testing.T) {
	c, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.HostReadInterval != time.Hour || c.HostReadWithin != 24*time.Hour || c.HostOfflineMax != 168*time.Hour || len(c.HostsIntermittent) != 0 {
		t.Fatalf("defaults: %v %v %v %v", c.HostReadInterval, c.HostReadWithin, c.HostOfflineMax, c.HostsIntermittent)
	}
	c, err = load(t, "host_read_interval: 30m\nhost_read_within: 12h\nhost_offline_max: 72h\nhosts_intermittent: [laptop1, laptop2]\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.HostReadInterval != 30*time.Minute || c.HostReadWithin != 12*time.Hour || c.HostOfflineMax != 72*time.Hour || len(c.HostsIntermittent) != 2 {
		t.Fatalf("parsed: %+v", c)
	}
	for name, extra := range map[string]string{
		"interval negative":            "host_read_interval: -1m\n",
		"within negative":              "host_read_within: -1h\n",
		"interval over window":         "host_read_interval: 25h\n",
		"interval over the set window": "host_read_interval: 2h\nhost_read_within: 1h\n",
		"offline max negative":         "host_offline_max: -1h\n",
		"a worker link identity":       "hosts_intermittent: [w-bugfix-laptop1]\n",
		"an empty name":                "hosts_intermittent: ['']\n",
	} {
		if _, err := load(t, extra); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
