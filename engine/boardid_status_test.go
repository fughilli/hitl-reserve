package engine

import (
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/runner"
)

func TestStatusReportsAttachedBoardIdentity(t *testing.T) {
	old := BoardProbe
	t.Cleanup(func() { BoardProbe = old })
	BoardProbe = func(c runner.Component) (runner.BoardIdentity, bool) {
		switch c.Name {
		case "c6-a":
			return runner.BoardIdentity{DevicePath: "/dev/serial/by-path/p1", Port: "8-1", Serial: "7C:0C:5F:CB:7D:9C"}, true
		case "c6-b":
			return runner.BoardIdentity{DevicePath: "/dev/serial/by-path/p2", Port: "1-3", Serial: "58:E6:C5:F9:83:C8"}, true
		}
		return runner.BoardIdentity{}, false
	}
	units := []runner.Unit{
		{Name: "a", Type: "esp32c6", Components: []runner.Component{{Name: "c6-a"}}},
		{Name: "b", Type: "esp32c6", Components: []runner.Component{{Name: "c6-b", MatchSerial: "58:E6:C5:F9:83:C8"}}},
		{Name: "phone", Type: "android", Components: []runner.Component{{Name: "android-dev", Kind: "network"}}},
	}
	s := New("h", time.Minute, newFakeRunner(), WithUnits(units)).Status()
	byName := map[string]int{}
	for i, u := range s.Units {
		byName[u.Name] = i
	}
	a := s.Units[byName["a"]]
	if a.SerialPinned || a.Components[0].Port != "8-1" || a.Components[0].Serial != "7C:0C:5F:CB:7D:9C" ||
		a.Components[0].DevicePath != "/dev/serial/by-path/p1" || a.Components[0].SerialPinned {
		t.Fatalf("port-keyed unit status = %+v / %+v", a, a.Components[0])
	}
	b := s.Units[byName["b"]]
	if !b.SerialPinned || !b.Components[0].SerialPinned || b.Components[0].MatchSerial != "58:E6:C5:F9:83:C8" ||
		b.Components[0].Serial != "58:E6:C5:F9:83:C8" {
		t.Fatalf("pinned unit status = %+v / %+v", b, b.Components[0])
	}
	p := s.Units[byName["phone"]].Components[0]
	if p.Serial != "" || p.Port != "" {
		t.Fatalf("network component got a board: %+v", p)
	}
}
