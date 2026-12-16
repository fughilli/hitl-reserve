package topology

import (
	"reflect"
	"strings"
	"testing"

	"github.com/fughilli/hitl-reserve/api"
)

func fleet() Tree {
	return Tree{
		"site:lab":       {Kind: "site"},
		"rack:a":         {Kind: "rack", Parent: "site:lab"},
		"ap:{host}":      {Kind: "rf", Parent: "rack:a"},
		"rfmatrix:rig-4": {Kind: "rf-conducted", Parent: "ap:rig-4"},
		"ap:rig-4":       {Kind: "rf", Parent: "rack:a"},
	}
}

func TestExpandAndValidate(t *testing.T) {
	tr := fleet().Expand("rig-2")
	if _, ok := tr["ap:rig-2"]; !ok {
		t.Fatalf("ap:{host} not expanded: %v", tr)
	}
	if err := tr.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateErrors(t *testing.T) {
	for name, tr := range map[string]Tree{
		"no kind":        {"a": {}},
		"unknown parent": {"a": {Kind: "rf", Parent: "b"}},
		"cycle":          {"a": {Kind: "rf", Parent: "b"}, "b": {Kind: "rack", Parent: "a"}},
	} {
		if err := tr.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		} else if !strings.Contains(err.Error(), "domain") {
			t.Errorf("%s: unhelpful error %v", name, err)
		}
	}
}

func TestClosureAndShared(t *testing.T) {
	tr := fleet().Expand("rig-2")
	got := tr.Closure([]string{"rfmatrix:rig-4"})
	want := []string{"ap:rig-4", "rack:a", "rfmatrix:rig-4", "site:lab"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("closure = %v, want %v", got, want)
	}
	// rig-2 and rig-4 units share the rack and the site, not an RF domain.
	sh := tr.Shared([]string{"ap:rig-2"}, []string{"rfmatrix:rig-4"})
	if !reflect.DeepEqual(sh, []string{"rack:a", "site:lab"}) {
		t.Fatalf("shared = %v", sh)
	}
	if rf := tr.OfKind([]string{"rfmatrix:rig-4"}, "rf"); !reflect.DeepEqual(rf, []string{"ap:rig-4"}) {
		t.Fatalf("OfKind rf = %v", rf)
	}
	if tr.Closure(nil) != nil {
		t.Fatal("closure of nothing should be nil")
	}
	if err := tr.Check([]string{"ap:rig-9"}); err == nil {
		t.Fatal("unknown domain accepted")
	}
}

func TestScarceCaps(t *testing.T) {
	caps := [][]string{
		{"flash", "led-strip"}, {"flash", "led-strip"}, {"flash", "led-strip"}, {"flash", "led-strip"},
		{"flash", "led-strip", "logic-analyzer-led-strip"}, {"flash", "logic-analyzer-led-strip"},
	}
	got := ScarceCaps(caps, 3, map[string]bool{"jtag": true})
	if !reflect.DeepEqual(got, []string{"jtag", "logic-analyzer-led-strip"}) {
		t.Fatalf("scarce = %v", got)
	}
	got = ScarceCaps(caps, 3, map[string]bool{"logic-analyzer-led-strip": false})
	if len(got) != 0 {
		t.Fatalf("override false ignored: %v", got)
	}
	_ = api.DomainInfo{}
}
