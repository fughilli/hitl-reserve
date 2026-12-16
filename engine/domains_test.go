package engine

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/runner"
)

func domainTree() map[string]api.DomainInfo {
	return map[string]api.DomainInfo{
		"site:lab":   {Kind: "site"},
		"ap:{host}":  {Kind: "rf", Parent: "site:lab"},
		"rfmatrix:x": {Kind: "rf-conducted", Parent: "ap:{host}"},
	}
}

func c6(name string, caps ...string) runner.Unit {
	return runner.Unit{Name: name, Type: "esp32c6", Capabilities: append([]string{"flash"}, caps...),
		Components: []runner.Component{{Name: name}}}
}

func TestDomainsDefaultAndExpand(t *testing.T) {
	u0 := c6("c6-0")
	u0.Domains = []string{"rfmatrix:x"}
	m := New("rig-2", time.Minute, newFakeRunner(),
		WithUnits([]runner.Unit{u0, c6("c6-1")}),
		WithDomains(domainTree(), []string{"ap:{host}"}))
	st := m.Status()
	if _, ok := st.Domains["ap:rig-2"]; !ok || st.Domains["rfmatrix:x"].Parent != "ap:rig-2" {
		t.Fatalf("registry not expanded for the host: %+v", st.Domains)
	}
	want := map[string][]string{
		"c6-0": {"ap:rig-2", "rfmatrix:x", "site:lab"},
		"c6-1": {"ap:rig-2", "site:lab"},
	}
	for _, u := range st.Units {
		if !reflect.DeepEqual(u.Domains, want[u.Name]) {
			t.Errorf("%s domains = %v, want %v", u.Name, u.Domains, want[u.Name])
		}
	}
}

func TestDomainsAppliedToHotPluggedUnits(t *testing.T) {
	m := New("rig-4", time.Minute, newFakeRunner(), WithDomains(domainTree(), []string{"ap:{host}"}))
	m.SyncUnits(context.Background(), []runner.Unit{c6("c6-9")})
	st := m.Status()
	if len(st.Units) != 1 || !reflect.DeepEqual(st.Units[0].Domains, []string{"ap:rig-4", "site:lab"}) {
		t.Fatalf("hot-plugged unit domains: %+v", st.Units)
	}
	// A re-sync of the same (undeclared) unit is not a spec change.
	_, removed := m.SyncUnits(context.Background(), []runner.Unit{c6("c6-9")})
	if len(removed) != 0 {
		t.Fatalf("unexpected removal %v", removed)
	}
}

func TestNoDomainsLeavesStatusUnchanged(t *testing.T) {
	m := New("h", time.Minute, newFakeRunner(), WithUnits([]runner.Unit{c6("a"), c6("b"), c6("c"), c6("d")}))
	st := m.Status()
	if st.Domains != nil {
		t.Fatalf("domains = %v", st.Domains)
	}
	for _, u := range st.Units {
		if u.Domains != nil {
			t.Fatalf("%s has domains %v", u.Name, u.Domains)
		}
	}
	if st.ScarceCaps != nil {
		t.Fatalf("4 boards with the same caps have nothing scarce, got %v", st.ScarceCaps)
	}
}

func TestScarceCapsDerivedAndOverridden(t *testing.T) {
	units := []runner.Unit{c6("a"), c6("b"), c6("c"), c6("d"), c6("la-0", "logic-analyzer-led-strip"), c6("la-1", "logic-analyzer-led-strip")}
	m := New("h", time.Minute, newFakeRunner(), WithUnits(units))
	if got := m.ScarceCaps(); !reflect.DeepEqual(got, []string{"logic-analyzer-led-strip"}) {
		t.Fatalf("derived scarce = %v", got)
	}
	m = New("h", time.Minute, newFakeRunner(), WithUnits(units),
		WithScarceCaps(map[string]bool{"logic-analyzer-led-strip": false, "flash": true}, 0))
	if got := m.Status().ScarceCaps; !reflect.DeepEqual(got, []string{"flash"}) {
		t.Fatalf("overridden scarce = %v", got)
	}
	m = New("h", time.Minute, newFakeRunner(), WithUnits(units), WithScarceCaps(nil, 1))
	if got := m.ScarceCaps(); got != nil {
		t.Fatalf("threshold 1: scarce = %v", got)
	}
}
