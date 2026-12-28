package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/dutnet"
	"github.com/fughilli/hitl-reserve/engine"
	"github.com/fughilli/hitl-reserve/runner"
	"github.com/fughilli/hitl-reserve/wifi"
)

type ipRunner struct{ noopRunner }

func (ipRunner) EnvIP(context.Context, string) (string, error) { return "10.88.0.2", nil }

func dutNetLog(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestDutBoardsIdentity(t *testing.T) {
	old := engine.BoardProbe
	t.Cleanup(func() { engine.BoardProbe = old })
	engine.BoardProbe = func(c runner.Component) (runner.BoardIdentity, bool) {
		if c.Name == "swapped" { // another board sits on the port now
			return runner.BoardIdentity{Serial: "98:88:E0:00:00:02"}, true
		}
		return runner.BoardIdentity{}, false // mid-reset
	}
	logs := dutNetLog(t)
	usb := func(name, serial string, macs ...string) runner.Unit {
		return runner.Unit{Name: name, Components: []runner.Component{{Name: name, Kind: "usb",
			Env: map[string]string{"HITL_ADAPTER_SERIAL": serial}, StationMACs: macs}}}
	}
	units := []runner.Unit{
		usb("resetting", "98:88:E0:00:00:01"), usb("swapped", "98:88:E0:00:00:01"),
		usb("p4", "", "B0:A6:04:00:00:01", "nonsense"),
		{Name: "pi", Components: []runner.Component{{Name: "pi", Kind: "network", Address: "dut-pi.local"}}},
	}
	got := dutBoards(units)
	dutBoards(units)
	want := []dutnet.Board{
		{Unit: "resetting", MACs: []string{"98:88:e0:00:00:01", "9a:88:e0:00:00:01"}},
		{Unit: "swapped", MACs: []string{"98:88:e0:00:00:02", "9a:88:e0:00:00:02"}},
		{Unit: "p4", MACs: []string{"b0:a6:04:00:00:01", "b2:a6:04:00:00:01"}},
		{Unit: "pi", Addrs: []string{"dut-pi.local"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if strings.Count(logs.String(), `"nonsense" is not a MAC`) != 1 {
		t.Fatalf("log:\n%s", logs)
	}
}

// A host that cannot filter still serves, and says that nothing is isolated.
func TestDutGuardWhereItCannotWork(t *testing.T) {
	st := wifi.NewWithSource("ap0", "/nonexistent", "/nonexistent", nil, nil)
	mgr := engine.New("h", time.Minute, ipRunner{})
	ok := dutNetConfig{Mode: dutnet.ModeEnforce, Unknown: dutnet.UnknownAllow, NFT: "nft", StateDir: t.TempDir()}
	hostNet := ok
	hostNet.HostNet = true
	for name, c := range map[string]struct {
		cfg dutNetConfig
		run runner.Runner
		st  *wifi.Stations
	}{"net-host": {hostNet, ipRunner{}, st}, "no container": {ok, noopRunner{}, st}, "no AP": {ok, ipRunner{}, nil}} {
		logs := dutNetLog(t)
		g, err := newDutGuard(c.cfg, mgr, c.run, c.st)
		if g != nil || err != nil || !strings.Contains(logs.String(), "NOT isolated") {
			t.Errorf("%s: %v %v %s", name, g, err, logs)
		}
	}
	if g, err := newDutGuard(ok, mgr, ipRunner{}, st); g == nil || err != nil {
		t.Fatalf("%v %v", g, err)
	}
	for _, bad := range []dutNetConfig{{Mode: "on", Unknown: "allow"}, {Mode: "enforce", Unknown: "maybe"}} {
		if _, err := newDutGuard(bad, mgr, ipRunner{}, st); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// The daemon end to end, with a missing nft: reservations work, the log and the
// metrics say they are not isolated, and with nft back the rules name both sides.
func TestDutGuardOverTheDaemon(t *testing.T) {
	logs := dutNetLog(t)
	dir := t.TempDir()
	leases := filepath.Join(dir, "leases")
	_ = os.WriteFile(leases, []byte("0 98:88:e0:00:00:01 10.42.0.11 * *\n0 98:88:e0:00:00:02 10.42.0.12 * *\n"), 0o644)
	st := wifi.NewWithSource("ap0", leases, filepath.Join(dir, "noarp"), nil, nil)
	unit := func(n, serial string) runner.Unit {
		return runner.Unit{Name: n, Components: []runner.Component{{Name: n, Env: map[string]string{"HITL_ADAPTER_SERIAL": serial}}}}
	}
	mgr := engine.New("h", time.Minute, ipRunner{}, engine.WithUnits([]runner.Unit{
		unit("u1", "98:88:E0:00:00:01"), unit("u2", "98:88:E0:00:00:02")}))
	r := mgr.Reserve(context.Background(), api.ReserveRequest{Owner: "o", SSHPublicKey: "k", Unit: "u1"})
	if r.State != api.StateActive {
		t.Fatalf("%+v", r)
	}
	g, err := newDutGuard(dutNetConfig{Mode: "enforce", Unknown: "allow", NFT: filepath.Join(dir, "nft"), StateDir: dir}, mgr, ipRunner{}, st)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	g.ReadHost(ctx)
	g.Sync(ctx)
	if !strings.Contains(logs.String(), "NOT isolated") {
		t.Fatalf("log:\n%s", logs)
	}
	var m bytes.Buffer
	writeDutNetMetrics(&m, "h", "ws", g)
	if !strings.Contains(m.String(), `hitl_dutnet_up{host="h",mode="enforce",unknown="allow",workspace="ws"} 0`) {
		t.Fatalf("metrics:\n%s", &m)
	}
	_ = os.WriteFile(filepath.Join(dir, "nft"), []byte("#!/bin/sh\n[ \"$1\" = -f ] && cat > "+dir+"/rules\nexit 0\n"), 0o755)
	g.Sync(ctx)
	rules, _ := os.ReadFile(filepath.Join(dir, "rules"))
	for _, want := range []string{"own { 10.88.0.2 . 10.42.0.11 }", "taken { 10.88.0.2 . 10.42.0.12 }"} {
		if !strings.Contains(string(rules), want) {
			t.Errorf("no %q in\n%s", want, rules)
		}
	}
}
