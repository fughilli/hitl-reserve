package dutnet

// The rules against a real kernel: network namespaces stand in for a rig (routing
// between the container bridge and the AP, with NetworkManager's shared-mode table
// as the rigs have it), its reservation containers and its boards.
//
//	sudo -E env DUTNET_KERNEL=1 "$(command -v go)" test -run Kernel -v ./dutnet
//
// Needs root, ip and nft. The CI workflow runs it.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain doubles as the board and container processes, re-run inside a namespace.
func TestMain(m *testing.M) {
	switch os.Getenv("DUTNET_ROLE") {
	case "serve": // a board: echo on :443
		l, err := net.Listen("tcp4", ":443")
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("up")
		for {
			c, err := l.Accept()
			if err != nil {
				os.Exit(1)
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	case "dial": // a container: connect, then echo stdin's lines through the board
		c, err := net.DialTimeout("tcp4", os.Getenv("DUTNET_ADDR")+":443", dialTimeout)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println("connected")
		in, back := bufio.NewScanner(os.Stdin), bufio.NewReader(c)
		for in.Scan() {
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			_, err := fmt.Fprintln(c, in.Text())
			if err == nil {
				_, err = back.ReadString('\n')
			}
			fmt.Println("echo:", err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// dialTimeout leaves room for several SYN retries (1, 3, 7 s) on a slow machine.
const dialTimeout = 10 * time.Second

type rig struct {
	t *testing.T
	p string // namespace prefix
}

func (r *rig) sh(script string) string {
	r.t.Helper()
	out, err := exec.Command("sh", "-ec", strings.ReplaceAll(script, "@", r.p)).CombinedOutput()
	if err != nil {
		r.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

func (r *rig) proc(ns, role, addr string) *exec.Cmd {
	cmd := exec.Command("ip", "netns", "exec", r.p+ns, os.Args[0])
	cmd.Env = append(os.Environ(), "DUTNET_ROLE="+role, "DUTNET_ADDR="+addr)
	return cmd
}

// dial connects from container ns to addr: "" when it got through, else the error.
func (r *rig) dial(ns, addr string) string {
	out, _ := r.proc(ns, "dial", addr).Output()
	s := strings.TrimSpace(string(out))
	if s == "connected" {
		return ""
	}
	return s
}

func (r *rig) reaches(ns, addr string) {
	r.t.Helper()
	if e := r.dial(ns, addr); e != "" {
		r.t.Errorf("%s -> %s: want it to connect, got %s", ns, addr, e)
	}
}

// refused wants the error the reject gives, which comes at once, not a timeout.
func (r *rig) refused(ns, addr string) {
	r.t.Helper()
	if e := r.dial(ns, addr); !strings.Contains(e, "no route to host") {
		r.t.Errorf("%s -> %s: want a refusal, got %q", ns, addr, e)
	}
}

// held wants the silence of a drop.
func (r *rig) held(ns, addr string) {
	r.t.Helper()
	if e := r.dial(ns, addr); !strings.Contains(e, "timeout") {
		r.t.Errorf("%s -> %s: want it held back, got %q", ns, addr, e)
	}
}

// session is an open connection from a container to a board.
type session struct {
	in  io.Writer
	out *bufio.Reader
}

func (r *rig) open(ns, addr string) *session {
	r.t.Helper()
	cmd := r.proc(ns, "dial", addr)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	s := &session{in, bufio.NewReader(out)}
	if l, _ := s.out.ReadString('\n'); l != "connected\n" {
		r.t.Fatalf("%s -> %s: %s", ns, addr, l)
	}
	return s
}

func (s *session) alive() bool {
	fmt.Fprintln(s.in, "ping")
	l, _ := s.out.ReadString('\n')
	return l == "echo: <nil>\n"
}

func (r *rig) nft(ctx context.Context, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", r.p + "rig", "nft"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// newRig builds the namespaces: containers c1..c4 at 10.88.0.1N behind podman0,
// boards b1..b4 at 10.42.0.1N behind ap0, and lan, a board on another network.
func newRig(t *testing.T) *rig {
	if os.Getenv("DUTNET_KERNEL") == "" {
		t.Skip("set DUTNET_KERNEL=1 (root) to test against the kernel")
	}
	r := &rig{t, fmt.Sprintf("dn%d", os.Getpid())}
	t.Cleanup(func() {
		_ = exec.Command("sh", "-c", "for n in $(ip netns list | cut -d' ' -f1 | grep ^"+r.p+"); do ip netns del $n; done").Run()
	})
	r.sh(`
ip netns add @rig
R="ip -n @rig"
$R link set lo up
for br in podman0:10.88.0.1/16 ap0:10.42.0.1/24 end0:192.168.68.1/22; do
  $R link add ${br%%:*} type bridge; $R addr add ${br#*:} dev ${br%%:*}; $R link set ${br%%:*} up
done
join() { # ns bridge addr gateway
  ip netns add @$1; ip -n @$1 link set lo up
  $R link add v$1 type veth peer name eth0 netns @$1
  $R link set v$1 master $2 up
  ip -n @$1 addr add $3 dev eth0; ip -n @$1 link set eth0 up; ip -n @$1 route add default via $4
}
for i in 1 2 3 4; do
  join c$i podman0 10.88.0.1$i/16 10.88.0.1
  join b$i ap0 10.42.0.1$i/24 10.42.0.1
done
join lan end0 192.168.68.50/22 192.168.68.1
ip netns exec @rig sh -c 'echo 1 > /proc/sys/net/ipv4/ip_forward'`)
	// The table NetworkManager installs for a shared-mode AP, plus the rigs' accept
	// for the container bridge and podman's masquerade.
	if out, err := r.nft(context.Background(), `
table ip nm-shared-ap0 {
	chain nat_postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr 10.42.0.0/24 ip daddr != 10.42.0.0/24 masquerade
	}
	chain filter_forward {
		type filter hook forward priority filter; policy accept;
		iifname "podman0" oifname "ap0" accept
		ip daddr 10.42.0.0/24 oifname "ap0" ct state { established, related } accept
		ip saddr 10.42.0.0/24 iifname "ap0" accept
		iifname "ap0" oifname "ap0" accept
		iifname "ap0" reject
		oifname "ap0" reject
	}
}
table ip nat {
	chain post {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr 10.88.0.0/16 ip daddr != 10.88.0.0/16 masquerade
	}
}
`, "-f", "-"); err != nil {
		t.Fatalf("base rules: %v %s", err, out)
	}
	for _, ns := range []string{"b1", "b2", "b3", "b4", "lan"} {
		cmd := r.proc(ns, "serve", "")
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		if l, _ := bufio.NewReader(out).ReadString('\n'); l != "up\n" {
			t.Fatalf("%s: %s", ns, l)
		}
	}
	return r
}

func mac(i int) string { return fmt.Sprintf("98:88:e0:00:00:0%d", i) }

// rigHost: units u1..u4 (boards b1..b4, all leased); c1+c2 run gang reservation G on
// u1+u2, c3 runs S on u3, and u4 is idle.
func rigHost() *fakeHost {
	h := &fakeHost{
		envs: []Env{{ID: "G", Reservation: "G", Owner: "mesh", Unit: "u1"}, {ID: "G-1", Reservation: "G", Owner: "mesh", Unit: "u2"},
			{ID: "S", Reservation: "S", Owner: "gate", Unit: "u3"}},
		ips:    map[string]string{"G": "10.88.0.11", "G-1": "10.88.0.12", "S": "10.88.0.13", "X": "10.88.0.14"},
		claims: map[string]string{},
	}
	for i := 1; i <= 4; i++ {
		h.boards = append(h.boards, board(fmt.Sprintf("u%d", i), mac(i)))
		h.stations = append(h.stations, Station{IP: fmt.Sprintf("10.42.0.1%d", i), MAC: mac(i)})
	}
	return h
}

// start runs a guard and waits until its rules are in place. The returned stop ends
// it as a daemon restart does.
func (r *rig) start(h Host, mode, unknown string) (*Guard, func()) {
	r.t.Helper()
	g := New("ap0", mode, unknown, h, r.nft)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.Run(ctx); close(done) }()
	stop := func() { cancel(); <-done }
	r.t.Cleanup(stop)
	r.until("the rules are in place", func() bool { return g.Stats().Up })
	return g, stop
}

func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(time.Minute); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("not within a minute: %s", what)
		}
	}
}

func TestKernelIsolation(t *testing.T) {
	r := newRig(t)
	logs := captureLog(t)
	h := rigHost()
	r.reaches("c3", "10.42.0.11") // the bug: without rules any container reaches any board
	victim := r.open("c1", "10.42.0.11")
	g, _ := r.start(h, ModeEnforce, UnknownAllow)

	for _, c := range []string{"c1", "c2"} { // both containers of the gang, both boards
		r.reaches(c, "10.42.0.11")
		r.reaches(c, "10.42.0.12")
		r.refused(c, "10.42.0.13") // another reservation's
		r.refused(c, "10.42.0.14") // idle
	}
	r.reaches("c3", "10.42.0.13")
	r.refused("c3", "10.42.0.11")
	r.reaches("c3", "192.168.68.50") // a board on another network is not ours to filter
	r.held("c4", "10.42.0.11")       // a container the daemon does not know (yet)
	r.reaches("c4", "192.168.68.50")
	if !victim.alive() {
		t.Error("putting the rules in place cut a session with an own board")
	}
	g.Report(context.Background())
	if want := "REFUSED reservation S (gate, unit u3) -> 10.42.0.11: that address is board u1, held by reservation G (mesh)"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

func TestKernelBoardChangesAddress(t *testing.T) {
	r := newRig(t)
	captureLog(t)
	h := rigHost()
	g, _ := r.start(h, ModeEnforce, UnknownDeny)
	s := r.open("c1", "10.42.0.11")

	// u1 leaves .11 for .99; u3 (another reservation's) is given .11.
	r.sh("ip -n @b1 addr del 10.42.0.11/24 dev eth0; ip -n @b1 addr add 10.42.0.99/24 dev eth0; ip -n @b1 route replace default via 10.42.0.1")
	r.sh("ip -n @b3 addr del 10.42.0.13/24 dev eth0; ip -n @b3 addr add 10.42.0.11/24 dev eth0; ip -n @b3 route replace default via 10.42.0.1; ip -n @rig neigh flush dev ap0")
	h.set(func() { h.stations[0].IP, h.stations[2].IP = "10.42.0.99", "10.42.0.11" })
	r.reaches("c1", "10.42.0.99") // dialled at once: a SYN sent before the lease is read is retried
	r.until("the old address is off limits", func() bool { e := r.dial("c1", "10.42.0.11"); return e != "" })
	r.refused("c1", "10.42.0.11")
	r.reaches("c3", "10.42.0.11")
	if s.alive() {
		t.Error("the old session still talks to the other board's address")
	}

	// The board joins another network: its new address there is not filtered.
	r.sh("ip -n @rig link set vb2 master end0; ip -n @b2 addr flush dev eth0; ip -n @b2 addr add 192.168.68.60/22 dev eth0; ip -n @b2 route add default via 192.168.68.1")
	r.reaches("c2", "192.168.68.60")
	// ... and comes back with another address.
	r.sh("ip -n @rig link set vb2 master ap0; ip -n @b2 addr flush dev eth0; ip -n @b2 addr add 10.42.0.98/24 dev eth0; ip -n @b2 route add default via 10.42.0.1")
	h.set(func() { h.stations[1].IP = "10.42.0.98" })
	r.reaches("c2", "10.42.0.98")
	if s := g.Stats(); s.Failures != 0 {
		t.Errorf("%+v", s)
	}
}

func TestKernelUnknownStation(t *testing.T) {
	r := newRig(t)
	captureLog(t)
	h := rigHost()
	h.stations[3].MAC = "02:0c:6a:00:00:01" // u4's board came up on a random MAC
	h.envs = append(h.envs, Env{ID: "X", Reservation: "X", Owner: "p4", Unit: "u4"})
	_, stop := r.start(h, ModeEnforce, UnknownAllow)
	r.reaches("c4", "10.42.0.14")
	r.reaches("c3", "10.42.0.14") // the stated gap of "allow": nobody is known to own it
	h.set(func() { h.claims["10.42.0.14"] = "X" })
	r.until("the claim shuts others out", func() bool { e := r.dial("c3", "10.42.0.14"); return e != "" })
	r.reaches("c4", "10.42.0.14")
	stop()

	h.set(func() { h.claims = map[string]string{} })
	r.start(h, ModeEnforce, UnknownDeny)
	if e := r.dial("c4", "10.42.0.14"); !strings.Contains(e, "timeout") {
		t.Errorf("deny: want a drop, got %q", e)
	}
	h.set(func() { h.claims["10.42.0.14"] = "X" })
	r.reaches("c4", "10.42.0.14")
	r.refused("c3", "10.42.0.14")
}

func TestKernelDaemonRestartAndDeath(t *testing.T) {
	old := Expiry
	Expiry = 15 * time.Second
	defer func() { Expiry = old }()
	r := newRig(t)
	captureLog(t)
	h := rigHost()
	_, stop := r.start(h, ModeEnforce, UnknownDeny)
	time.Sleep(Expiry + 2*time.Second)
	r.refused("c3", "10.42.0.11") // renewed past its expiry while the daemon lives
	s := r.open("c1", "10.42.0.11")
	stop()
	r.refused("c3", "10.42.0.11") // the isolation holds while the daemon restarts
	_, stop = r.start(h, ModeEnforce, UnknownDeny)
	r.refused("c3", "10.42.0.11")
	if !s.alive() {
		t.Error("the restart cut a running session")
	}
	stop() // for good: everything is allowed again once the bindings expire
	r.until("the rules let go", func() bool { e := r.dial("c3", "10.42.0.11"); return e == "" })
	r.reaches("c1", "10.42.0.12")
}

// The daemon restarts while it hands out a reservation: the container runs, but the old
// daemon never got to add it to the rules.
func TestKernelRestartWhileHandingOut(t *testing.T) {
	old := Expiry
	Expiry = 40 * time.Second
	defer func() { Expiry = old }()
	r := newRig(t)
	logs := captureLog(t)
	h := rigHost()
	_, stop := r.start(h, ModeEnforce, UnknownAllow)
	running := r.open("c1", "10.42.0.11")
	stop()
	h.set(func() { h.envs = append(h.envs, Env{ID: "X", Reservation: "X", Owner: "new", Unit: "u4"}) })
	r.held("c4", "10.42.0.11") // another reservation's board, while no daemon runs
	r.reaches("c3", "10.42.0.13")

	// A connection to its own board begun meanwhile gets through once the daemon is back.
	early := make(chan string)
	go func() { early <- r.dial("c4", "10.42.0.14") }()
	time.Sleep(500 * time.Millisecond)
	g, stop := r.start(h, ModeEnforce, UnknownAllow)
	if e := <-early; e != "" {
		t.Errorf("own board, dialled during the restart: %s", e)
	}
	r.refused("c4", "10.42.0.11")
	if !running.alive() {
		t.Error("the restart cut a running session")
	}
	g.Report(context.Background())
	if want := "held back reservation X (new, unit u4) -> 10.42.0.11"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}

	// The daemon stays away: a container started after that is not held back for good.
	stop()
	h.set(func() { h.envs = h.envs[:3] })
	_, stop = r.start(h, ModeEnforce, UnknownAllow)
	r.held("c4", "10.42.0.14")
	stop()
	r.until("the hold lets go", func() bool { return r.dial("c4", "10.42.0.14") == "" })
	r.reaches("c1", "10.42.0.11")
}

func TestKernelObserveRefusesNothing(t *testing.T) {
	r := newRig(t)
	logs := captureLog(t)
	g, _ := r.start(rigHost(), ModeObserve, UnknownDeny)
	r.reaches("c3", "10.42.0.11")
	r.reaches("c4", "10.42.0.11")
	g.Report(context.Background())
	if !strings.Contains(logs.String(), "would hold back a container no reservation is known for (10.88.0.14) -> 10.42.0.11") {
		t.Errorf("log:\n%s", logs)
	}
	if !strings.Contains(logs.String(), "would refuse reservation S (gate, unit u3) -> 10.42.0.11") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestKernelTableDeletedAndBrokenNft(t *testing.T) {
	r := newRig(t)
	logs := captureLog(t)
	h := rigHost()
	broken := false
	g := New("ap0", ModeEnforce, UnknownAllow, h, func(ctx context.Context, in string, args ...string) (string, error) {
		if broken {
			return "boom", errors.New("exit status 1")
		}
		return r.nft(ctx, in, args...)
	})
	ctx := context.Background()
	g.ReadHost(ctx)
	g.Sync(ctx)
	r.refused("c3", "10.42.0.11")
	r.sh("ip netns exec @rig nft delete table ip " + Table)
	h.set(func() { h.stations[3].IP = "10.42.0.77" })
	g.Sync(ctx) // the update fails on the missing table ...
	g.Sync(ctx) // ... which is recreated
	r.refused("c3", "10.42.0.11")
	broken = true
	h.set(func() { h.stations[3].IP = "10.42.0.78" })
	g.Sync(ctx)
	r.reaches("c1", "10.42.0.11")
	if g.Stats().Up || !strings.Contains(logs.String(), "ERROR: rules not updated") {
		t.Errorf("%+v\n%s", g.Stats(), logs)
	}
}
