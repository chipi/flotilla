package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/chipi/flotilla/internal/hostcheck"
)

// hostCheck is `flotilla host check [NAME]` (RFC-0018 §10): each host's three layers, one line per layer and its
// evidence under it, and HOST CHECK PASS only when every layer of every host passed (an unknown is not a pass).
func hostCheck(name string) int {
	var rs []hostcheck.Result
	if name != "" {
		var r hostcheck.Result
		get("/v1/hosts/"+name+"/check", &r)
		rs = []hostcheck.Result{r}
	} else {
		var out struct{ Hosts []hostcheck.Result }
		get("/v1/hosts/check", &out)
		rs = out.Hosts
	}
	return printHostChecks(os.Stdout, rs)
}

func printHostChecks(w io.Writer, rs []hostcheck.Result) int {
	failed := []string{}
	for _, r := range rs {
		fmt.Fprintf(w, "%s: %s\n", r.Host, r.Verdict)
		for _, l := range r.Layers {
			fmt.Fprintf(w, "  %-9s %s\n", l.Name, l.Verdict)
			for _, e := range l.Evidence {
				fmt.Fprintf(w, "    %-7s %s\n", e.Verdict, e.Text)
			}
		}
		if r.Verdict != hostcheck.Pass {
			failed = append(failed, r.Host+" "+string(r.Verdict))
		}
	}
	if len(rs) == 0 {
		fmt.Fprintln(w, "HOST CHECK FAIL: no enrolled host")
		return 1
	}
	if len(failed) > 0 {
		fmt.Fprintf(w, "HOST CHECK FAIL: %s (of %d hosts)\n", strings.Join(failed, ", "), len(rs))
		return 1
	}
	fmt.Fprintf(w, "HOST CHECK PASS: %d hosts\n", len(rs))
	return 0
}

// hostProbe is `flotilla host probe NAME ACTION [KEY=VALUE ...]`: one read action on a host for an operator. The output is
// shown here once; flotillad keeps only its hash. PROBE PASS when the host ran it.
func hostProbe(host, action string, kvs []string) int {
	params := map[string]string{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			need(nil, 1, "host probe NAME ACTION [KEY=VALUE ...]")
		}
		params[k] = v
	}
	httpTimeout = 2 * time.Minute
	var out struct {
		ExecutionID string `json:"execution_id"`
		Status      string `json:"status"`
		ExitCode    int    `json:"exit_code"`
		Output      string `json:"output"`
		OutputSHA   string `json:"output_sha256"`
		Detail      string `json:"detail"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(do("POST", "/v1/hosts/"+host+"/probe", map[string]any{"action": action, "params": params}), &out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	return printProbe(os.Stdout, host, action, out.ExecutionID, out.Status, out.Detail, out.Output, out.ExitCode)
}

func printProbe(w io.Writer, host, action, id, status, detail, output string, exit int) int {
	if output != "" {
		fmt.Fprintln(w, strings.TrimRight(output, "\n"))
	}
	if detail != "" {
		fmt.Fprintln(w, "detail:", detail)
	}
	if status == "done" {
		fmt.Fprintf(w, "PROBE PASS: %s on %s (execution %s)\n", action, host, id)
		return 0
	}
	fmt.Fprintf(w, "PROBE FAIL: %s on %s (execution %s): %s, exit %d\n", action, host, id, status, exit)
	return 1
}
