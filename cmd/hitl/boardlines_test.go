package main

import (
	"reflect"
	"testing"

	"github.com/fughilli/hitl-reserve/api"
)

func TestBoardLines(t *testing.T) {
	u := api.UnitStatus{Components: []api.ComponentStatus{
		{Name: "c6-a", Port: "8-1", Serial: "7C:0C:5F:CB:7D:9C"},
		{Name: "c6-cal", SerialPinned: true, MatchSerial: "AA"},
		{Name: "android-dev", Kind: "network"},
	}}
	want := []string{
		"board c6-a: serial 7C:0C:5F:CB:7D:9C port 8-1",
		"board c6-cal: serial - port (nothing attached) pinned to AA",
	}
	if got := boardLines(u); !reflect.DeepEqual(got, want) {
		t.Fatalf("boardLines = %q", got)
	}
}
