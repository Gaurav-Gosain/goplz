package goplz

import (
	"slices"
	"strings"
	"testing"
)

// TestStdListMatchesGoList: the standard library list that completion
// reads from GOROOT/src is the list of go list std for the installed Go,
// without running go list. Completion of a bare name used to run go list
// std on first use: 5 s on a cold build cache.
func TestStdListMatchesGoList(t *testing.T) {
	env := testEnv(t)
	out, err := goCmd(env, "", "list", "std")
	if err != nil {
		t.Skip(err)
	}
	want := strings.Fields(string(out))
	got := stdList(buildContextOf(env))
	slices.Sort(want)
	slices.Sort(got)
	var missing, extra []string
	for _, p := range want {
		if _, ok := slices.BinarySearch(got, p); !ok {
			missing = append(missing, p)
		}
	}
	for _, p := range got {
		if _, ok := slices.BinarySearch(want, p); !ok {
			extra = append(extra, p)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("std list differs from go list std (%d packages): missing %v, extra %v", len(want), missing, extra)
	}
}
