package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/fughilli/hitl-reserve/api"
)

// cmdLimits shows or changes a host's live concurrency limits.
//
//	hitl limits [--host URL]                       # every host in the pool
//	hitl limits --host URL --set max=6,esp32p4-c6=2 [--reason TEXT]
//	hitl limits --host URL --set esp32c6=0         # 0 removes a class cap
//	hitl limits --host URL --reset                 # back to the daemon's flag defaults
//
// Changes need the host's admin token: --token, $HITL_ADMIN_TOKEN, or
// --token-file (the daemon writes it to <state-dir>/admin-token).
func cmdLimits(args []string) error {
	fs, opts := commonFlags("limits")
	set := fs.String("set", "", "change limits: comma-separated KEY=N, KEY is max (the host cap, 0 = unlimited) or a unit class (0 removes its cap)")
	replace := fs.Bool("replace", false, "with --set: the given classes replace all per-class caps")
	reset := fs.Bool("reset", false, "drop the runtime override and return to the daemon's flag defaults")
	reason := fs.String("reason", "", "why (logged by the daemon and kept in the limits)")
	token := fs.String("token", os.Getenv("HITL_ADMIN_TOKEN"), "admin token (default $HITL_ADMIN_TOKEN)")
	tokenFile := fs.String("token-file", "", "read the admin token from this file")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)

	if *set == "" && !*reset {
		hosts := poolHosts(*opts)
		if len(hosts) == 0 {
			return fmt.Errorf("no host (set --host or $HITL_HOSTS)")
		}
		for _, base := range hosts {
			var l api.Limits
			if err := doJSON(http.MethodGet, base+"/limits", nil, &l); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", base, err)
				continue
			}
			printLimits(base, l, *asJSON)
		}
		return nil
	}
	base, err := singleHost(*opts)
	if err != nil {
		return err
	}
	tok := strings.TrimSpace(*token)
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		tok = strings.TrimSpace(string(b))
	}
	if tok == "" {
		return fmt.Errorf("changing limits needs the host's admin token (--token, $HITL_ADMIN_TOKEN or --token-file; it is <state-dir>/admin-token on the host)")
	}
	method, body := http.MethodDelete, []byte(nil)
	if !*reset {
		req, err := parseLimitsSet(*set)
		if err != nil {
			return err
		}
		req.Replace, req.Reason = *replace, *reason
		body, _ = json.Marshal(req)
		method = http.MethodPut
	}
	rq, err := http.NewRequest(method, base+"/admin/limits", bytes.NewReader(body))
	if err != nil {
		return err
	}
	rq.Header.Set("Authorization", "Bearer "+tok)
	rq.Header.Set("Content-Type", "application/json")
	rq.Header.Set("X-HITL-Actor", defaultOwner())
	resp, err := httpClient.Do(rq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var l api.Limits
	if err := json.Unmarshal(data, &l); err != nil {
		return err
	}
	printLimits(base, l, *asJSON)
	return nil
}

func parseLimitsSet(s string) (api.LimitsRequest, error) {
	req := api.LimitsRequest{PerClass: map[string]int{}}
	for _, kv := range splitCSV(s) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return req, fmt.Errorf("--set %q: want KEY=N", kv)
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 {
			return req, fmt.Errorf("--set %q: N must be a non-negative integer", kv)
		}
		k = strings.TrimSpace(k)
		if k == "max" || k == "host" || k == "max_concurrent" {
			req.MaxConcurrent = &n
		} else {
			req.PerClass[k] = n
		}
	}
	if len(req.PerClass) == 0 {
		req.PerClass = nil
	}
	return req, nil
}

func printLimits(base string, l api.Limits, asJSON bool) {
	if asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"host": base, "limits": l})
		return
	}
	capStr := func(n int) string {
		if n == 0 {
			return "unlimited"
		}
		return strconv.Itoa(n)
	}
	src := l.Source
	if l.SetAt != nil {
		src += fmt.Sprintf(", set %s by %s", l.SetAt.Local().Format("2006-01-02 15:04"), l.SetBy)
		if l.Reason != "" {
			src += fmt.Sprintf(" (%s)", l.Reason)
		}
	}
	fmt.Printf("%s  host cap %s, %d units active, %d queued  [%s]\n", base, capStr(l.MaxConcurrent), l.Usage.ActiveUnits, l.Usage.Queued, src)
	classes := map[string]bool{}
	for c := range l.PerClass {
		classes[c] = true
	}
	for c := range l.Usage.UnitsByClass {
		classes[c] = true
	}
	names := make([]string, 0, len(classes))
	for c := range classes {
		names = append(names, c)
	}
	sort.Strings(names)
	for _, c := range names {
		lim := "-"
		if n, ok := l.PerClass[c]; ok {
			lim = strconv.Itoa(n)
		}
		fmt.Printf("  %-16s cap %-3s active %d/%d units\n", c, lim, l.Usage.ActiveByClass[c], l.Usage.UnitsByClass[c])
	}
	if l.Defaults != nil && l.Source == api.LimitsSourceAdmin {
		fmt.Printf("  (flag defaults: host %s, per class %v; `hitl limits --reset` returns to them)\n", capStr(l.Defaults.MaxConcurrent), l.Defaults.PerClass)
	}
}
