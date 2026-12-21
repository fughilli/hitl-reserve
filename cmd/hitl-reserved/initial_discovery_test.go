package main

import (
	"context"
	"errors"
	"testing"

	"github.com/fughilli/hitl-reserve/runner"
)

type fakeScanner struct {
	units []runner.Unit
	err   error
}

func (f fakeScanner) Scan() ([]runner.Unit, error) { return f.units, f.err }

type fakeSyncer struct{ got []runner.Unit }

func (f *fakeSyncer) SyncUnits(_ context.Context, units []runner.Unit) (added, removed []string) {
	f.got = units
	for _, u := range units {
		added = append(added, u.Name)
	}
	return added, nil
}

// A restarted daemon must list its discovered boards before it serves (#mid-CI redeploy
// made /status empty and pinned reserves 400 "unknown unit" for one poll interval).
func TestInitialDiscoverySyncsBeforeServing(t *testing.T) {
	s := &fakeSyncer{}
	initialDiscovery(context.Background(), fakeScanner{units: []runner.Unit{{Name: "c6-a"}, {Name: "c6-b"}}}, s)
	if len(s.got) != 2 || s.got[0].Name != "c6-a" {
		t.Fatalf("initial scan not synced: %+v", s.got)
	}
}

func TestInitialDiscoveryScanErrorLeavesUnitsAlone(t *testing.T) {
	s := &fakeSyncer{}
	initialDiscovery(context.Background(), fakeScanner{err: errors.New("glob: boom")}, s)
	if s.got != nil {
		t.Fatalf("a failed scan must not sync (would drop units): %+v", s.got)
	}
}
