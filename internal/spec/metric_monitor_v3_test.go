package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricMonitorV3IsANewVersionAndV2IsUntouched(t *testing.T) {
	lib, err := LoadLibrary(repoBlocks)
	if err != nil {
		t.Fatal(err)
	}
	v2, v3 := lib[BlockRef{"metric-monitor", 2}], lib[BlockRef{"metric-monitor", 3}]
	if v2 == nil || v3 == nil {
		t.Fatalf("v2 %v, v3 %v", v2, v3)
	}
	var names []string
	for _, p := range v2.Params {
		names = append(names, p.Name)
	}
	if got := strings.Join(names, " "); got != "action metric size_metric group_by exclude clear_after step" {
		t.Errorf("metric-monitor@2 params are %s: v2 stays as it was", got)
	}
	for _, want := range []string{"metric", "size_metric", "group_by", "exclude", "clear_after", "step", "window", "horizon", "floor", "hold", "open_after", "clear_factor", "floor_clear"} {
		if _, ok := v3.ParamByName(want); !ok {
			t.Errorf("metric-monitor@3 has no %s", want)
		}
	}
	for _, opt := range []string{"exclude", "clear_after", "step", "window", "horizon", "floor", "hold", "open_after", "clear_factor", "floor_clear"} {
		if p, _ := v3.ParamByName(opt); !p.Optional {
			t.Errorf("metric-monitor@3 %s is optional: a flow that omits it takes the default", opt)
		}
	}
	if v3.Role != RoleMonitor || !strings.Contains(v3.Command, "metric_monitor_v3.py --kind {{case_kind}}") {
		t.Errorf("metric-monitor@3: %s %q", v3.Role, v3.Command)
	}
	for _, c := range v3.Code {
		if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(c))); err != nil {
			t.Errorf("metric-monitor@3 names code %s, which the repo does not have: %v", c, err)
		}
	}
}
