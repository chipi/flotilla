package main

import (
	"fmt"
	"io"
	"os"
	"strings"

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
