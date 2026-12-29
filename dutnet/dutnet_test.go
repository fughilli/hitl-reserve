package dutnet

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStationMACs(t *testing.T) {
	for in, want := range map[string][]string{
		"98:88:E0:00:00:0a": {"98:88:e0:00:00:0a", "9a:88:e0:00:00:0a"}, // factory + alternate_mac
		"02:0c:6a:01:02:03": {"02:0c:6a:01:02:03"},
		"5B90177207":        nil, // a CH343's serial
		"":                  nil,
		"01:00:5e:00:00:01": nil, // group address
	} {
		if got := StationMACs(in); !reflect.DeepEqual(got, want) {
			t.Errorf("StationMACs(%q) = %v, want %v", in, got, want)
		}
	}
}

func board(unit, serial string, addrs ...string) Board {
	return Board{Unit: unit, MACs: StationMACs(serial), Addrs: addrs}
}

func TestOwners(t *testing.T) {
	boards := []Board{
		board("c6-a", "98:88:E0:00:00:0A"), board("c3-b", "AC:27:6E:00:00:0B"),
		board("p4-c", "B0:A6:04:00:00:0C"), // the MAC of a P4's radio chip
		board("pi-1", "", "dut-pi-2.local"), board("pi-2", "", "10.42.0.50:8443"),
	}
	got := Owners(boards, []Station{
		{IP: "10.42.0.1", MAC: "98:88:e0:00:00:0a"},
		{IP: "10.42.0.2", MAC: "9a:88:e0:00:00:0a"}, // the same board on its alternate MAC
		{IP: "10.42.0.3", MAC: "ac:27:6e:00:00:0b"},
		{IP: "10.42.0.4", MAC: "b0:a6:04:00:00:0c"},
		{IP: "10.42.0.5", MAC: "b8:27:eb:00:00:01", Hostname: "dut-pi-2"},
		{IP: "10.42.0.50", MAC: "b8:27:eb:00:00:02"},
		{IP: "10.42.0.6", MAC: "02:0c:6a:00:00:06"},                      // random MAC, claimed
		{IP: "10.42.0.7", MAC: "02:0c:6a:00:00:07"},                      // random MAC, nobody's
		{IP: "10.42.0.8", MAC: "98:88:e0:00:00:0a"},                      // claimed by another: the MAC wins
		{IP: "10.42.0.9", MAC: "02:0c:6a:00:00:09", Hostname: "esp32c6"}, // host name of no unit
		{IP: "fe80::1", MAC: "98:88:e0:00:00:0a"},
	}, map[string]string{"10.42.0.6": "r1", "10.42.0.8": "r1"})
	want := map[string]Owner{
		"10.42.0.1": {Units: []string{"c6-a"}}, "10.42.0.2": {Units: []string{"c6-a"}},
		"10.42.0.3": {Units: []string{"c3-b"}}, "10.42.0.4": {Units: []string{"p4-c"}},
		"10.42.0.5": {Units: []string{"pi-1"}}, "10.42.0.50": {Units: []string{"pi-2"}},
		"10.42.0.6": {Reservation: "r1"}, "10.42.0.7": {}, "10.42.0.9": {},
		"10.42.0.8": {Units: []string{"c6-a"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestMakeSharesAGangsBoards(t *testing.T) {
	envs := []Env{
		{Reservation: "g", Unit: "a", IP: "10.88.0.2"}, {Reservation: "g", Unit: "b", IP: "10.88.0.3"},
		{Reservation: "s", Unit: "c", IP: "10.88.0.4"}, {Reservation: "n", Unit: "d"}, // no address: unguarded
	}
	p := Make(envs, map[string]Owner{
		"10.42.0.1": {Units: []string{"a"}}, "10.42.0.2": {Units: []string{"b"}},
		"10.42.0.3": {Units: []string{"c"}}, "10.42.0.4": {Units: []string{"idle"}}, "10.42.0.5": {},
	})
	if want := []string{"10.88.0.2", "10.88.0.3", "10.88.0.4"}; !reflect.DeepEqual(p.Guarded, want) {
		t.Fatalf("guarded %v", p.Guarded)
	}
	own := []Pair{{"10.88.0.2", "10.42.0.1"}, {"10.88.0.2", "10.42.0.2"}, {"10.88.0.3", "10.42.0.1"},
		{"10.88.0.3", "10.42.0.2"}, {"10.88.0.4", "10.42.0.3"}}
	if !reflect.DeepEqual(p.Own, own) {
		t.Fatalf("own %v", p.Own)
	}
	if len(p.Taken) != 3*4-len(own) {
		t.Fatalf("taken %v", p.Taken)
	}
	for _, q := range p.Taken {
		if q.Dst == "10.42.0.5" {
			t.Fatal("an unknown station counted as taken")
		}
	}
}

func TestParseSet(t *testing.T) {
	// As nft 1.1.3 prints a set with timeouts, and one without.
	for _, elem := range []string{
		`{"elem":{"val":{"concat":["10.88.0.2","10.42.0.9"]},"timeout":600,"expires":599}}`,
		`{"concat":["10.88.0.2","10.42.0.9"]}`,
	} {
		ps, err := parseSet(`{"nftables":[{"metainfo":{"version":"1.1.3"}},{"set":{"name":"refused","elem":[` + elem + `]}}]}`)
		if err != nil || !reflect.DeepEqual(ps, []Pair{{"10.88.0.2", "10.42.0.9"}}) {
			t.Fatalf("%v %v", ps, err)
		}
	}
	if ps, err := parseSet(`{"nftables":[{"set":{"name":"refused"}}]}`); err != nil || ps != nil {
		t.Fatalf("empty set: %v %v", ps, err)
	}
}

// fakeHost is a scripted daemon.
type fakeHost struct {
	mu       sync.Mutex
	envs     []Env
	boards   []Board
	stations []Station
	claims   map[string]string
	ips      map[string]string
	ipErr    error
	notes    []string
}

func (h *fakeHost) set(f func()) { h.mu.Lock(); defer h.mu.Unlock(); f() }
func (h *fakeHost) Envs() []Env {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Env(nil), h.envs...)
}
func (h *fakeHost) Boards() []Board {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Board(nil), h.boards...)
}
func (h *fakeHost) EnvIP(_ context.Context, id string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ips[id], h.ipErr
}
func (h *fakeHost) Stations() []Station {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Station(nil), h.stations...)
}
func (h *fakeHost) Claims() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for k, v := range h.claims {
		out[k] = v
	}
	return out
}
func (h *fakeHost) Note(res, text string) { h.set(func() { h.notes = append(h.notes, res+": "+text) }) }

func captureLog(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func twoBoards() *fakeHost {
	return &fakeHost{
		envs:   []Env{{ID: "r1", Reservation: "r1", Owner: "gate", Unit: "c6-a"}, {ID: "r2", Reservation: "r2", Owner: "victim", Unit: "c6-b"}},
		boards: []Board{board("c6-a", "98:88:E0:00:00:0A"), board("c6-b", "98:88:E0:00:00:0B")},
		stations: []Station{{IP: "10.42.0.1", MAC: "98:88:e0:00:00:0a"},
			{IP: "10.42.0.2", MAC: "98:88:e0:00:00:0b"}},
		ips: map[string]string{"r1": "10.88.0.2", "r2": "10.88.0.3"},
	}
}

func TestGuardUpdatesOnlyOnChangeAndRenews(t *testing.T) {
	captureLog(t)
	h := twoBoards()
	var scripts []string
	now := time.Unix(1e9, 0)
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(_ context.Context, in string, args ...string) (string, error) {
		if args[0] == "-j" {
			return "", errors.New("no table")
		}
		scripts = append(scripts, in)
		return "", nil
	})
	g.now = func() time.Time { return now }
	ctx := context.Background()
	g.Sync(ctx)
	if len(scripts) != 0 {
		t.Fatal("rules written before the daemon's state was read")
	}
	g.ReadHost(ctx)
	g.Sync(ctx)
	g.Sync(ctx)
	if len(scripts) != 1 || !strings.Contains(scripts[0], `oifname "ap0"`) || !strings.Contains(scripts[0], "10.88.0.2 . 10.42.0.2") {
		t.Fatalf("want the table once, got %q", scripts)
	}
	// The board moves to a new address: the next lease read updates the sets.
	h.set(func() { h.stations[0].IP = "10.42.0.77" })
	g.Sync(ctx)
	if len(scripts) != 2 || strings.Contains(scripts[1], "delete table") || !strings.Contains(scripts[1], "own { 10.88.0.2 . 10.42.0.77") {
		t.Fatalf("after a move: %q", scripts[1:])
	}
	now = now.Add(Expiry / 2)
	g.Sync(ctx)
	if len(scripts) != 3 {
		t.Fatal("bindings not renewed before they expire")
	}
}

func TestGuardFailureIsLoudAndRecovers(t *testing.T) {
	logs := captureLog(t)
	h := twoBoards()
	fail := true
	var last string
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(_ context.Context, in string, args ...string) (string, error) {
		if fail {
			return "Error: Could not process rule: No such file or directory", errors.New("exit status 1")
		}
		if args[0] == "-f" {
			last = in
		}
		return `{"nftables":[]}`, nil
	})
	ctx := context.Background()
	g.ReadHost(ctx)
	for i := 0; i < 5; i++ {
		g.Sync(ctx)
	}
	if n := strings.Count(logs.String(), "NOT isolated"); n != 1 || !strings.Contains(logs.String(), "No such file") {
		t.Fatalf("want one clear error, got:\n%s", logs)
	}
	if s := g.Stats(); s.Up || s.Failures != 5 {
		t.Fatalf("stats %+v", s)
	}
	fail = false
	g.Sync(ctx)
	if !g.Stats().Up || !strings.Contains(last, "delete table") {
		t.Fatalf("not recreated after a failure: %+v %q", g.Stats(), last)
	}
}

func TestGuardNamesAContainerItCannotBind(t *testing.T) {
	logs := captureLog(t)
	h := twoBoards()
	h.ipErr = errors.New("podman inspect: boom")
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(context.Context, string, ...string) (string, error) { return "", nil })
	g.ReadHost(context.Background())
	if !strings.Contains(logs.String(), "reservation r1 (gate, unit c6-a): the boards are held back from it for 30s, then it is NOT isolated") {
		t.Fatalf("log:\n%s", logs)
	}
	h.set(func() { h.ipErr = nil })
	g.ReadHost(context.Background())
	if len(g.envs) != 2 {
		t.Fatalf("not retried: %v", g.envs)
	}
}

func TestHoldEndsWhenAnAddressStaysUnreadable(t *testing.T) {
	captureLog(t)
	h := twoBoards()
	var last string
	now := time.Unix(1e9, 0)
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(_ context.Context, in string, _ ...string) (string, error) {
		if in != "" {
			last = in
		}
		return `{"nftables":[]}`, nil
	})
	g.now = func() time.Time { return now }
	ctx := context.Background()
	step := func(want bool, when string) {
		t.Helper()
		g.ReadHost(ctx)
		g.Sync(ctx)
		if got := strings.Contains(last, `bridges { "podman0" timeout 115s }`); got != want {
			t.Fatalf("%s: holding back = %v, want %v:\n%s", when, got, want, last)
		}
	}
	step(true, "all addresses known")
	h.set(func() {
		h.ipErr = errors.New("boom")
		h.envs = append(h.envs, Env{ID: "r3", Reservation: "r3", Owner: "x", Unit: "c6-a"})
	})
	step(true, "one just started")
	now = now.Add(addrGrace)
	step(false, "one unreadable for the whole grace")
	h.set(func() { h.ipErr = nil; h.ips["r3"] = "10.88.0.4" })
	step(true, "readable again")

	g.Bridge = ""
	step(false, "switched off")
}

func TestReportWordsARefusal(t *testing.T) {
	logs := captureLog(t)
	h := twoBoards()
	sets := map[string]string{
		"refused": `{"nftables":[{"set":{"elem":[{"elem":{"val":{"concat":["10.88.0.2","10.42.0.2"]}}}]}}]}`,
		"unknown": `{"nftables":[{"set":{"elem":[{"elem":{"val":{"concat":["10.88.0.2","10.42.0.99"]}}}]}}]}`,
	}
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(_ context.Context, _ string, args ...string) (string, error) {
		return sets[args[len(args)-1]], nil
	})
	ctx := context.Background()
	g.ReadHost(ctx)
	g.Sync(ctx)
	g.Report(ctx)
	g.Report(ctx)
	want := "REFUSED reservation r1 (gate, unit c6-a) -> 10.42.0.2: that address is board c6-b, held by reservation r2 (victim)"
	if strings.Count(logs.String(), want) != 1 {
		t.Fatalf("want once: %q\nlog:\n%s", want, logs)
	}
	if !strings.Contains(logs.String(), "allowed reservation r1 (gate, unit c6-a) -> 10.42.0.99: no unit is known") {
		t.Fatalf("log:\n%s", logs)
	}
	if len(h.notes) != 1 || !strings.HasPrefix(h.notes[0], "r1: REFUSED") {
		t.Fatalf("notes %q", h.notes)
	}
	if s := g.Stats(); s.Refused != 1 || s.Strange != 1 {
		t.Fatalf("stats %+v", s)
	}
}

func TestClaimEndsWithItsReservation(t *testing.T) {
	captureLog(t)
	h := twoBoards()
	h.stations = append(h.stations, Station{IP: "10.42.0.60", MAC: "02:0c:6a:00:00:01"})
	h.claims = map[string]string{"10.42.0.60": "gone"}
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(context.Context, string, ...string) (string, error) { return "", nil })
	g.ReadHost(context.Background())
	g.Sync(context.Background())
	if g.owners["10.42.0.60"].Known() {
		t.Fatal("a released reservation's claim still blocks the station")
	}
}
