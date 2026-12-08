package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
)

// reportCmd prints a summary of each run log: request latency per method,
// the memory samples, the load and quiet times, the signature-change
// timings and the time to the first answer.
func reportCmd(files []string) {
	if len(files) == 0 {
		usage()
	}
	st := 0
	for _, f := range files {
		if err := report(f); err != nil {
			fmt.Fprintln(os.Stderr, "lspbench:", err)
			st = 1
		}
	}
	os.Exit(st)
}

func report(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	lat := map[string][]float64{}
	errs := map[string]int{}
	var methods []string
	var start, first float64 = -1, -1
	quiet := false
	var diags []string
	fmt.Printf("# %s\n\n", path)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		t, _ := ev["t"].(float64)
		switch ev["ev"] {
		case "start":
			if start < 0 {
				start = t
			}
		case "init", "quiet":
			quiet = quiet || ev["ev"] == "quiet"
			fmt.Printf("%s %v: %v ms", ev["ev"], ev["s"], ev["ms"])
			if ev["ev"] == "quiet" {
				fmt.Printf(" (ok %v, %v diagnostics in %v files)", ev["ok"], ev["diags"], ev["diag_files"])
			}
			fmt.Println()
		case "q":
			if first < 0 {
				first = t
			}
			m, _ := ev["m"].(string)
			if _, ok := lat[m]; !ok && errs[m] == 0 {
				methods = append(methods, m)
			}
			if ev["err"] != nil {
				errs[m]++
				continue
			}
			us, _ := ev["us"].(float64)
			lat[m] = append(lat[m], us/1000)
		case "mem":
			label, _ := ev["label"].(string)
			if label == "" {
				label = fmt.Sprint(ev["name"])
			}
			if ev["err"] != nil {
				fmt.Printf("memory %s: %v\n", label, ev["err"])
				continue
			}
			fmt.Printf("memory %s: RssAnon %v MB, VmRSS %v MB, VmHWM %v MB\n", label, ev["RssAnon_MB"], ev["VmRSS_MB"], ev["VmHWM_MB"])
		case "sigedit":
			if ev["err"] != nil {
				fmt.Printf("signature change: %v\n", ev["err"])
				continue
			}
			ms, _ := ev["ms"].(map[string]any)
			keys := make([]string, 0, len(ms))
			for k := range ms {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var parts []string
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s %v ms", k, ms[k]))
			}
			fmt.Printf("signature change, %v: %s\n", ev["phase"], strings.Join(parts, ", "))
		case "diag":
			sf, _ := ev["severity"].(float64)
			sev := map[float64]string{1: "error", 2: "warning", 3: "info", 4: "hint"}[sf]
			diags = append(diags, fmt.Sprintf("%s %s:%v [%s %v] %v", ev["s"], short(fmt.Sprint(ev["file"])), ev["line"], sev, ev["source"], ev["msg"]))
		case "fatal":
			fmt.Printf("fatal: %v\n", ev["err"])
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(diags) > 0 {
		slices.Sort(diags)
		diags = slices.Compact(diags)
		fmt.Printf("diagnostics at quiet (%d):\n", len(diags))
		for _, d := range diags {
			fmt.Println("  " + d)
		}
	}
	// The time to the first answer means something only in a plan that
	// queries at once, without waiting for the server to be quiet.
	if start >= 0 && first >= 0 && !quiet {
		fmt.Printf("first answer: %.0f ms after the server started\n", (first-start)*1000)
	}
	if len(methods) > 0 {
		fmt.Println()
		fmt.Println("| method | n | p50 ms | p90 ms | p99 ms | max ms | errors |")
		fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
		for _, m := range methods {
			v := lat[m]
			slices.Sort(v)
			fmt.Printf("| %s | %d | %s | %s | %s | %s | %d |\n", m, len(v), pct(v, 50), pct(v, 90), pct(v, 99), pct(v, 100), errs[m])
		}
	}
	fmt.Println()
	return nil
}

// pct returns the p-th percentile of sorted v by the nearest-rank method.
func pct(v []float64, p float64) string {
	if len(v) == 0 {
		return "-"
	}
	i := max(int(math.Ceil(p/100*float64(len(v))))-1, 0)
	x := v[min(i, len(v)-1)]
	switch {
	case x < 10:
		return fmt.Sprintf("%.2f", x)
	case x < 100:
		return fmt.Sprintf("%.1f", x)
	}
	return fmt.Sprintf("%.0f", x)
}
