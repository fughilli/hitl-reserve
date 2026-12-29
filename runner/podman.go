package runner

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fughilli/hitl-reserve/api"
)

// PodmanConfig configures how reservation environments are launched. Per-unit
// settings (ssh port, components, their device nodes and env) live on Unit and
// arrive at Start.
type PodmanConfig struct {
	// Image is the OCI image reference for the reservation environment. It must run
	// an sshd on :22 that installs the key mounted at /run/hitl/authorized_keys and
	// logs in $HITL_SSH_USER (see the reference entrypoint in docs/DESIGN.md).
	Image string
	// Host is the address holders use to reach this machine (e.g. its tailnet name).
	Host string
	// SSHUser is the login user inside the environment.
	SSHUser string
	// StateDir is a writable dir for per-reservation scratch (authorized_keys, the
	// private raw-USB tree).
	StateDir string
	// Podman is the podman binary (defaults to "podman" on PATH).
	Podman string
	// Privileged runs containers privileged. AVOID on a multi-unit host: a
	// privileged container bind-mounts the whole host /dev, so every unit's nodes
	// leak into every environment. With it off, a unit is confined to its explicit
	// --device nodes plus (with RawUSB) its own boards' nodes in a private
	// /dev/bus/usb. Kept as an escape hatch.
	Privileged bool
	// NetHost runs environments with the host network namespace (--network=host) so
	// they can drive host network interfaces directly — e.g. a WiFi radio over
	// nl80211 (iw/wpa_supplicant/hostapd) or a raw socket, which a bridged container
	// can't reach across net namespaces. Port publishing is a no-op under host
	// networking, so the environment's sshd binds the unit's port itself, injected
	// as HITL_SSH_PORT (the image's entrypoint reads it). ONLY safe on a single-unit
	// host: with several units their sshds would collide on host ports.
	NetHost bool
	// RawUSB gives each environment raw USB access to its unit's boards, isolated to
	// just those boards' nodes in a private /dev/bus/usb tree (see isolateUSB) that
	// tracks re-enumerations. Needed for libusb control paths (flashing, USB-JTAG,
	// SDR control). When a board's port can't be resolved it falls back to a
	// whole-bus mount so non-hardware reservations still start.
	RawUSB bool
	// AddressEnv is the env var a unit with exactly one network component's Address
	// is injected under (default "HITL_ADDRESS"). Every network component's address
	// is also injected as HITL_ADDRESS_<NAME> regardless.
	AddressEnv string
	// ExtraEnv is injected into every environment (e.g. a shared-resource broker URL
	// the toolbox uses to reach the daemon's logic analyzer).
	ExtraEnv map[string]string
	// Mounts are extra "-v" bind mounts added to every environment.
	Mounts []string
	// SystemdRun, when set (the systemd-run binary), starts each environment's
	// podman inside its own transient scope (hitl-env-<id>.scope under
	// machine.slice), so its conmon lives outside the daemon's service cgroup. A
	// daemon restart or redeploy then neither kills nor restarts running
	// environments; the new daemon re-adopts them (Adopt). Empty = conmon stays in
	// the caller's cgroup (fine when the daemon isn't a systemd service).
	SystemdRun string
	// Iptables is the iptables binary used to clear stale netavark port forwards
	// before an environment publishes its unit's port (see purgeStaleForwards).
	// Empty = "iptables" on PATH, else /run/current-system/sw/bin/iptables (NixOS);
	// "none" disables the check.
	Iptables string
	// FollowTTY makes each environment follow its boards' serial ttys across
	// re-enumeration instead of holding fixed tty numbers (see ttyfollow.go):
	// HITL_TTY becomes a stable /dev/hitl/serial-<component> link, the node behind
	// it moves with the board, and a node is never left on a number another board
	// can take. Not with Privileged (whole host /dev).
	FollowTTY bool
	// TTYGate (with FollowTTY) adds a cgroup device program that lets an
	// environment open only its boards' current tty numbers, also through a
	// handle it kept on purpose (an O_PATH fd). Off: the device cgroup allows the
	// tty major, and the follower's node removal and /dev sweep decide.
	TTYGate bool
}

// PodmanRunner implements Runner by shelling out to podman.
type PodmanRunner struct {
	cfg PodmanConfig
	mu  sync.Mutex
	// usbSync holds each reservation's raw-USB refresher cancel func, keeping its
	// private tree current across the boards' re-enumerations. Cancelled on Stop.
	usbSync map[string]func()
	// bound holds each environment's board bindings (boardbind.go), checked by
	// CheckBoards. Dropped on Stop.
	bound map[string]boundEnv
	// follow holds each environment's tty follower (FollowTTY), and late the
	// mismatch a background sync found, for CheckBoards to report.
	follow     map[string]*ttyFollower
	late       map[string]*BoardMismatchError
	followOnce sync.Once
	syncMu     sync.Mutex // one follower sync at a time (syncAllFollowers)
}

// NewPodman builds a PodmanRunner, filling defaults.
func NewPodman(cfg PodmanConfig) *PodmanRunner {
	if cfg.Podman == "" {
		cfg.Podman = "podman"
	}
	if cfg.SSHUser == "" {
		cfg.SSHUser = "agent"
	}
	if cfg.AddressEnv == "" {
		cfg.AddressEnv = "HITL_ADDRESS"
	}
	if cfg.Iptables == "" {
		cfg.Iptables = findIptables()
	}
	return &PodmanRunner{cfg: cfg, usbSync: map[string]func(){}, bound: map[string]boundEnv{},
		follow: map[string]*ttyFollower{}, late: map[string]*BoardMismatchError{}}
}

// containerName is deterministic per reservation so Stop/Cleanup can find it.
func containerName(id string) string { return "hitl-" + id }

func (p *PodmanRunner) podman(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, p.cfg.Podman, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (p *PodmanRunner) Start(ctx context.Context, id, owner, sshKey string, unit Unit) (*api.Endpoint, error) {
	name := containerName(id)
	// The container lifecycle (rm, run) runs to completion even if ctx is cancelled
	// — the daemon's ctx is cancelled by SIGTERM on every redeploy. Killing podman
	// mid-run leaks its netavark port forward (see lifecycleCtx).
	lctx, cancel := lifecycleCtx(ctx)
	defer cancel()
	_, _ = p.podman(lctx, "rm", "-f", name) // clear any stale container with this name
	if !p.cfg.NetHost {
		p.purgeStaleForwards(lctx, unit.SSHPort)
	}

	// Write the holder's authorized_keys to a per-reservation file and mount it.
	keyDir := filepath.Join(p.cfg.StateDir, id)
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir state: %w", err)
	}
	authKeys := filepath.Join(keyDir, "authorized_keys")
	if err := os.WriteFile(authKeys, []byte(strings.TrimSpace(sshKey)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write authorized_keys: %w", err)
	}

	args := []string{
		"run", "-d", "--name", name,
		"--label", "hitl=1",
		"--label", "hitl.owner=" + owner,
		"--label", "hitl.unit=" + unit.Name,
	}
	if p.cfg.NetHost {
		// Host networking: no bridge, so `-p` publishing is a no-op — the image's
		// sshd binds the unit port itself from HITL_SSH_PORT. Gives the environment
		// the host's interfaces (a WiFi radio, etc.) for full-stack RE.
		args = append(args, "--network=host", "-e", fmt.Sprintf("HITL_SSH_PORT=%d", unit.SSHPort))
	} else {
		// Bridge network: publish the environment's sshd (:22) on the unit's host
		// port so several units coexist without colliding.
		args = append(args, "-p", fmt.Sprintf("%d:22", unit.SSHPort))
	}
	args = append(args,
		"-v", authKeys+":/run/hitl/authorized_keys:ro",
		"-e", "HITL_SSH_USER="+p.cfg.SSHUser,
		"-e", "HITL_UNIT="+unit.Name,
	)
	if unit.Type != "" {
		args = append(args, "-e", "HITL_UNIT_TYPE="+unit.Type)
	}
	for _, k := range sortedKeys(p.cfg.ExtraEnv) {
		args = append(args, "-e", k+"="+p.cfg.ExtraEnv[k])
	}
	for _, m := range p.cfg.Mounts {
		// Skip a bind mount whose absolute host path doesn't exist, so an OPTIONAL
		// host resource (e.g. a dbus socket for BLE) never breaks a rig that lacks it
		// — podman -v would otherwise auto-create an empty dir at the host path and
		// mount that. Named volumes / relative sources (no leading '/') pass through.
		if host := mountHostPath(m); host != "" {
			if _, err := os.Stat(host); err != nil {
				log.Printf("podman: mount host path %q absent; skipping -v %s", host, m)
				continue
			}
		}
		args = append(args, "-v", m)
	}

	// Merge env across components (component env, then addresses), then unit-level
	// env (unit keys win). Collect USB ttys for raw-USB isolation across the unit.
	env := map[string]string{}
	var ttys, deviceArgs []string
	var devs []resolvedDevice
	var devComps []string // the component of each devs entry
	var addresses []string
	names := make([]string, 0, len(unit.Components))
	for _, c := range unit.Components {
		names = append(names, c.Name)
		cenv, err := componentEnv(c, probeBoard)
		if err != nil {
			return nil, err
		}
		for k, v := range cenv {
			env[k] = v
		}
		if c.Address != "" {
			addr := resolveAddr(c.Address)
			env["HITL_ADDRESS_"+envKey(c.Name)] = addr
			addresses = append(addresses, addr)
		}
		if c.Kind == "network" {
			continue // network components own no local board: no USB, no --device
		}
		for _, d := range c.Devices {
			if d == "" {
				continue
			}
			if tty := ttyOf(d); tty != "" {
				ttys = append(ttys, tty)
			}
			if rd, ok := resolveDevice(d); ok {
				devs = append(devs, rd)
				devComps = append(devComps, c.Name)
			} else {
				log.Printf("podman: device %q not present, skipping", d)
			}
		}
	}
	// Tie the environment to the serial of each board behind its ttys, refusing a
	// node that already belongs to another board (boardbind.go).
	boards, err := bindBoards(unit)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 1 {
		env[p.cfg.AddressEnv] = addresses[0]
	}
	env["HITL_COMPONENTS"] = strings.Join(names, ",")
	for k, v := range unit.Env {
		env[k] = v
	}
	// Serial ttys keep their host kernel name (see ttyname.go); env that named the
	// catalog path follows the rename. With FollowTTY the env names a stable link
	// instead, and the node behind it follows the board (ttyfollow.go).
	var fp *followPlan
	if p.cfg.FollowTTY && !p.cfg.Privileged {
		fp = planFollow(unit.Name, devs, devComps, boards)
	}
	plan := planDevices(devs)
	if fp != nil {
		plan = ttyPlan{devices: fp.devices, renames: fp.renames}
		for _, m := range fp.majors {
			deviceArgs = append(deviceArgs, "--device-cgroup-rule", fmt.Sprintf("c %d:* rwm", m))
		}
		deviceArgs = append(deviceArgs, "--cap-drop", "mknod", "--label", "hitl.follow=1")
	}
	for _, arg := range plan.devices {
		deviceArgs = append(deviceArgs, "--device", arg)
	}
	rewriteEnv(env, plan.renames)
	for _, k := range sortedKeys(env) {
		args = append(args, "-e", k+"="+env[k])
	}

	// Raw USB, isolated to this unit's boards (their nodes only), when enabled and
	// the unit has USB components; else the explicit --device mappings alone.
	if p.cfg.RawUSB && len(ttys) > 0 {
		args = append(args, p.isolateUSB(id, unit.Name, ttys)...)
	}
	args = append(args, deviceArgs...)
	if p.cfg.Privileged {
		args = append(args, "--privileged")
	}
	args = append(args, p.cfg.Image)

	if out, err := p.podmanRun(lctx, id, args); err != nil {
		return nil, &StartError{containerReason(err, out, args), fmt.Errorf("start: %w (%s)", err, out)}
	}
	p.bind(id, boundEnv{Unit: unit.Name, Boards: boards})
	if fp != nil {
		// Fail closed: an environment whose nodes can't be kept on its boards is
		// not handed out.
		if err := p.startFollow(lctx, id, fp.follower); err != nil {
			p.unbind(id)
			p.stopUSBSync(id)
			_, _ = p.podman(lctx, "rm", "-f", name)
			_ = os.RemoveAll(filepath.Join(p.cfg.StateDir, id))
			return nil, &StartError{"serial tty follow", fmt.Errorf("start: serial tty follow: %w", err)}
		}
	}
	// The catalog's tty names (and the host by-id symlinks) as symlinks to the host
	// kernel names. Best-effort: on failure the catalog paths stay plain nodes.
	if script := linkScript(plan.links); script != "" {
		if out, err := p.podman(ctx, "exec", "--user", "0", name, "sh", "-c", script); err != nil {
			log.Printf("podman: %s tty symlinks not made (catalog paths stay plain nodes): %v (%s)", name, err, strings.TrimSpace(out))
		}
	}
	// Don't report ready until sshd actually accepts (host-key gen + exec takes a
	// couple seconds), so holders don't race it.
	if err := waitTCP(ctx, fmt.Sprintf("127.0.0.1:%d", unit.SSHPort), 60*time.Second); err != nil {
		log.Printf("podman: %s sshd not ready: %v (returning endpoint anyway)", name, err)
	}
	log.Printf("podman: started %s (owner=%q unit=%s) sshd on %s:%d", name, owner, unit.Name, p.cfg.Host, unit.SSHPort)
	return &api.Endpoint{Host: p.cfg.Host, Port: unit.SSHPort, User: p.cfg.SSHUser}, nil
}

// isolateUSB returns the podman args exposing raw USB to this reservation, scoped
// to the unit's boards, and starts a refresher that keeps the private tree current
// across the boards' re-enumerations. Falls back to a whole-bus mount when no port
// resolves (e.g. no board attached), so non-hardware reservations still start.
func (p *PodmanRunner) isolateUSB(id, unitName string, ttys []string) []string {
	if _, err := os.Stat("/dev/bus/usb"); err != nil {
		return nil // no raw USB on this host at all
	}
	wholeBus := []string{"-v", "/dev/bus/usb:/dev/bus/usb", "--device-cgroup-rule", "c 189:* rwm"}

	var portDirs []string
	var nodes []usbNode
	for _, tty := range ttys {
		host := tty
		if r, err := filepath.EvalSymlinks(tty); err == nil {
			host = r
		}
		portDir, portID, err := resolveUSBPort(host)
		if err != nil {
			log.Printf("podman: %s raw-USB isolation for %s unavailable (%v)", unitName, tty, err)
			continue
		}
		node, err := readUSBNode(portDir)
		if err != nil {
			log.Printf("podman: %s raw-USB node for %s unavailable (port %s: %v)", unitName, tty, portID, err)
			continue
		}
		portDirs = append(portDirs, portDir)
		nodes = append(nodes, node)
	}
	if len(portDirs) == 0 {
		log.Printf("podman: %s no resolvable USB ports; whole-bus fallback", unitName)
		return wholeBus
	}

	destDir := filepath.Join(p.cfg.StateDir, id, "usb", "bus", "usb")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		log.Printf("podman: %s raw-USB isolation dir: %v; whole-bus fallback", unitName, err)
		return wholeBus
	}
	if err := syncUSBNodes(destDir, nodes); err != nil {
		log.Printf("podman: %s raw-USB node seed: %v; whole-bus fallback", unitName, err)
		return wholeBus
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	if prev := p.usbSync[id]; prev != nil {
		prev()
	}
	p.usbSync[id] = cancel
	p.mu.Unlock()
	go refreshUSBNodes(ctx, unitName, portDirs, destDir)

	log.Printf("podman: %s raw USB isolated to %d port(s) -> %s", unitName, len(portDirs), destDir)
	return []string{
		"-v", destDir + ":/dev/bus/usb",
		"--device-cgroup-rule", "c 189:* rwm",
		// Belt-and-suspenders: the container can't mknod a node for a neighbour's
		// board (unprivileged podman drops MKNOD already; make it explicit).
		"--cap-drop", "mknod",
	}
}

// refreshUSBNodes keeps destDir's node set current for the container's lifetime.
// A board re-enumerates on every reset (its node minor changes), so it polls each
// port and re-syncs. A briefly-absent board (mid-reset) keeps its last-known node
// through a grace window; only a board gone past the window is dropped.
func refreshUSBNodes(ctx context.Context, unitName string, portDirs []string, destDir string) {
	const interval = 1 * time.Second
	const grace = 5 * time.Second
	t := time.NewTicker(interval)
	defer t.Stop()
	lastGood := map[string]usbNode{}
	absentSince := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			var nodes []usbNode
			for _, pd := range portDirs {
				node, err := readUSBNode(pd)
				if err != nil {
					if absentSince[pd].IsZero() {
						absentSince[pd] = now
					}
					if now.Sub(absentSince[pd]) < grace {
						if n, ok := lastGood[pd]; ok {
							nodes = append(nodes, n) // hold through a reset
						}
					}
					continue
				}
				delete(absentSince, pd)
				lastGood[pd] = node
				nodes = append(nodes, node)
			}
			if err := syncUSBNodes(destDir, nodes); err != nil {
				log.Printf("podman: %s raw-USB refresh: %v", unitName, err)
			}
		}
	}
}

// stopUSBSync cancels and forgets a reservation's raw-USB refresher, if any.
func (p *PodmanRunner) stopUSBSync(id string) {
	p.mu.Lock()
	if cancel := p.usbSync[id]; cancel != nil {
		cancel()
		delete(p.usbSync, id)
	}
	p.mu.Unlock()
}

func (p *PodmanRunner) Stop(ctx context.Context, id string) error {
	p.stopUSBSync(id)
	p.unbind(id)
	p.unfollow(id)
	p.mu.Lock()
	delete(p.late, id)
	p.mu.Unlock()
	name := containerName(id)
	lctx, cancel := lifecycleCtx(ctx)
	defer cancel()
	_, err := p.podman(lctx, "rm", "-f", "-t", "5", name)
	_ = os.RemoveAll(filepath.Join(p.cfg.StateDir, id))
	if err != nil && !strings.Contains(err.Error(), "no such container") {
		return err
	}
	return nil
}

// podmanRun runs `podman run …` for reservation id, inside its own transient
// systemd scope when SystemdRun is configured (see PodmanConfig.SystemdRun).
func (p *PodmanRunner) podmanRun(ctx context.Context, id string, args []string) (string, error) {
	if p.cfg.SystemdRun == "" {
		return p.podman(ctx, args...)
	}
	full := append([]string{"--scope", "--quiet", "--collect", "--slice=machine.slice",
		"--unit=" + scopeName(id), "--description=hitl reservation environment " + id,
		"--", p.cfg.Podman}, args...)
	cmd := exec.CommandContext(ctx, p.cfg.SystemdRun, full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("systemd-run podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// lifecycleTimeout bounds one podman lifecycle call (rm, run) once it is detached
// from its caller's cancellation.
const lifecycleTimeout = 3 * time.Minute

// lifecycleCtx returns a context for a podman call that creates or removes a
// container: it keeps ctx's values but NOT its cancellation, bounded by
// lifecycleTimeout instead.
//
// Why: the daemon's root ctx is cancelled by SIGTERM, i.e. on every redeploy, and
// exec.CommandContext SIGKILLs the child on cancel. A `podman run -p PORT:22`
// killed after netavark installed the port forward but before podman recorded the
// container's network state leaves the forward behind: `podman rm` of the half
// made container cannot tear it down. The orphan DNAT rule (to a dead IP) sits
// ahead of every later container's rule for the same unit port, so every later
// reservation on that unit is handed an endpoint whose ssh times out (hitl-rig-1
// :2223, 2026-12-21 21:20Z onward). Letting podman finish instead leaves either a
// running container the persisted state re-adopts, or one Recover removes cleanly.
func lifecycleCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), lifecycleTimeout)
}

// scopeName is the transient scope an environment's conmon runs in.
func scopeName(id string) string { return "hitl-env-" + id }

// Adopt re-attaches to an environment an earlier daemon started: the container
// must still be running, and its raw-USB refresher (an in-process goroutine that
// died with the old daemon) is restarted over the same private /dev/bus/usb tree.
func (p *PodmanRunner) Adopt(ctx context.Context, id string, unit Unit) error {
	name := containerName(id)
	out, err := p.podman(ctx, "inspect", "--format", "{{.State.Running}} {{index .Config.Labels \"hitl.unit\"}}", name)
	if err != nil {
		return fmt.Errorf("container %s: %w", name, err)
	}
	f := strings.Fields(out)
	if len(f) == 0 || f[0] != "true" {
		return fmt.Errorf("container %s is not running (%s)", name, strings.TrimSpace(out))
	}
	if len(f) > 1 && unit.Name != "" && f[1] != unit.Name {
		return fmt.Errorf("container %s runs unit %s, not %s", name, f[1], unit.Name)
	}
	// Keep checking the boards it was granted: the bindings the earlier daemon
	// saved, else (an environment from before bindings) the ones discovery
	// promised, resolved now.
	if b, ok := loadBindings(p.cfg.StateDir, id); ok {
		p.mu.Lock()
		p.bound[id] = b
		p.mu.Unlock()
	} else if boards, err := bindBoards(unit); err != nil {
		return err
	} else {
		p.bind(id, boundEnv{Unit: unit.Name, Boards: boards})
	}
	if f, ok := loadFollow(p.cfg.StateDir, id); ok {
		if err := p.startFollow(ctx, id, f); err != nil {
			return fmt.Errorf("container %s: serial tty follow: %w", name, err)
		}
	} else if lbl, err := p.podman(ctx, "inspect", "--format", "{{index .Config.Labels \"hitl.follow\"}}", name); err == nil && strings.TrimSpace(lbl) == "1" {
		// Fail closed: it was started following its ttys (its device cgroup
		// opens the whole tty major), and without the state nothing keeps its
		// nodes on its boards.
		return fmt.Errorf("container %s follows its ttys but its follow state is missing", name)
	}
	destDir := filepath.Join(p.cfg.StateDir, id, "usb", "bus", "usb")
	if _, err := os.Stat(destDir); err == nil {
		var portDirs []string
		for _, tty := range unitTTYs(unit) {
			host := tty
			if r, err := filepath.EvalSymlinks(tty); err == nil {
				host = r
			}
			if portDir, _, err := resolveUSBPort(host); err == nil {
				portDirs = append(portDirs, portDir)
			}
		}
		if len(portDirs) > 0 {
			rctx, cancel := context.WithCancel(context.Background())
			p.mu.Lock()
			if prev := p.usbSync[id]; prev != nil {
				prev()
			}
			p.usbSync[id] = cancel
			p.mu.Unlock()
			go refreshUSBNodes(rctx, unit.Name, portDirs, destDir)
		} else {
			log.Printf("podman: adopt %s: no USB port resolves for %s now; raw-USB tree left as is", name, unit.Name)
		}
	}
	return nil
}

// EnvIP returns an environment's address on the podman bridge.
func (p *PodmanRunner) EnvIP(ctx context.Context, id string) (string, error) {
	out, err := p.podman(ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", containerName(id))
	if err != nil {
		return "", err
	}
	f := strings.Fields(out)
	if len(f) != 1 || net.ParseIP(f[0]) == nil {
		return "", fmt.Errorf("container %s: want one bridge address, got %q", containerName(id), strings.TrimSpace(out))
	}
	return f[0], nil
}

// unitTTYs lists the host serial ttys of a unit's local (non-network) components.
func unitTTYs(unit Unit) []string {
	var ttys []string
	for _, c := range unit.Components {
		if c.Kind == "network" {
			continue
		}
		for _, d := range c.Devices {
			if d == "" {
				continue
			}
			if tty := ttyOf(d); tty != "" {
				ttys = append(ttys, tty)
			}
		}
	}
	return ttys
}

// CleanupExcept removes every labeled container whose reservation id is not in
// keep (the re-adopted ones), e.g. one whose holder was released while the daemon
// was down.
func (p *PodmanRunner) CleanupExcept(ctx context.Context, keep map[string]bool) error {
	p.mu.Lock()
	for id, cancel := range p.usbSync {
		if !keep[id] {
			cancel()
			delete(p.usbSync, id)
		}
	}
	p.mu.Unlock()
	out, err := p.podman(ctx, "ps", "-a", "--filter", "label=hitl=1", "--format", "{{.Names}}")
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(out) {
		id := strings.TrimPrefix(name, "hitl-")
		if keep[id] {
			continue
		}
		if _, err := p.podman(ctx, "rm", "-f", name); err != nil {
			log.Printf("cleanup: %v", err)
		}
		_ = os.RemoveAll(filepath.Join(p.cfg.StateDir, id))
	}
	return nil
}

// Cleanup removes every container we labeled, e.g. after a daemon crash.
func (p *PodmanRunner) Cleanup(ctx context.Context) error {
	p.mu.Lock()
	for id, cancel := range p.usbSync {
		cancel()
		delete(p.usbSync, id)
	}
	p.mu.Unlock()

	out, err := p.podman(ctx, "ps", "-aq", "--filter", "label=hitl=1")
	if err != nil {
		return err
	}
	for _, cid := range strings.Fields(out) {
		if _, err := p.podman(ctx, "rm", "-f", cid); err != nil {
			log.Printf("cleanup: %v", err)
		}
	}
	return nil
}

// ttyOf returns the host tty path of a "host[:container]" device mapping when the
// container path is the pinned serial tty (or unset), else "". It anchors raw-USB
// isolation on the board's serial node. The host path may be a glob (e.g. a by-id
// path with a wildcard serial suffix); it is expanded to the first match so
// isolation sees the real tty, or "" when it matches nothing.
func ttyOf(d string) string {
	host, container := d, ""
	if i := strings.LastIndex(d, ":/"); i >= 0 {
		host, container = d[:i], d[i+1:]
	}
	if container != "" && container != "/dev/ttyACM0" && !strings.HasPrefix(container, "/dev/tty") {
		return ""
	}
	host, ok := globHostPath(host)
	if !ok {
		return ""
	}
	return host
}

// deviceMapping resolves one "host[:container]" --device spec into a concrete
// podman --device value, or ok=false if the host device isn't present. It splits
// on the last ":/" (a by-id name can itself contain colons, e.g. a MAC), expands a
// glob in the host path (e.g. a by-id path with a wildcard serial suffix) to its
// first match, and resolves any symlink to the real node (podman --device wants a
// real node, and it tracks a board that re-enumerated to a different ttyACMx since
// discovery).
func deviceMapping(d string) (arg string, ok bool) {
	rd, ok := resolveDevice(d)
	if !ok {
		return "", false
	}
	if rd.container != "" {
		return rd.real + ":" + rd.container, true
	}
	return rd.real, true
}

// resolveDevice is deviceMapping's resolution step, keeping the expanded host path
// (e.g. a by-id symlink) alongside the real node and the container path.
func resolveDevice(d string) (resolvedDevice, bool) {
	host, container := d, ""
	if i := strings.LastIndex(d, ":/"); i >= 0 {
		host, container = d[:i], d[i+1:]
	}
	host, ok := globHostPath(host)
	if !ok {
		return resolvedDevice{}, false
	}
	real := host
	if r, err := filepath.EvalSymlinks(host); err == nil {
		real = r
	}
	if _, err := os.Stat(real); err != nil {
		return resolvedDevice{}, false
	}
	return resolvedDevice{host: host, real: real, container: container}, true
}

// globHostPath expands a host device path that contains a shell glob
// metacharacter ("*", "?" or "[") to its first match, so a catalog device path
// with a wildcard (e.g. a by-id path whose serial suffix varies) resolves to a
// concrete node. Matches are sorted, so the choice is deterministic. A path with
// no metacharacter passes through unchanged. Returns ok=false when a glob matches
// nothing (or is malformed), so the caller treats the device as absent — the same
// behavior a literal missing path already gets.
func globHostPath(host string) (string, bool) {
	if !strings.ContainsAny(host, "*?[") {
		return host, true
	}
	matches, err := filepath.Glob(host)
	if err != nil || len(matches) == 0 {
		return "", false
	}
	sort.Strings(matches)
	return matches[0], true
}

// sortedKeys returns m's keys in sorted order, for deterministic arg ordering.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mountHostPath returns the host (source) path of a "-v" bind spec
// "host[:container[:opts]]" when it's an absolute path (so the caller can stat it),
// else "" (a named volume or relative source, which is not stat-checked).
func mountHostPath(spec string) string {
	host := spec
	if i := strings.IndexByte(spec, ':'); i >= 0 {
		host = spec[:i]
	}
	if strings.HasPrefix(host, "/") {
		return host
	}
	return ""
}

// envKey upper-cases a component name into an env-var-safe suffix.
func envKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// resolveAddr resolves a component management address to an IP the environment can
// dial. A network component may be given by hostname (e.g. foo.local), but the
// environment may lack an mDNS resolver, so resolve it HERE via `getent hosts`
// (the host glibc NSS) and inject the IP. An IP literal or empty passes through;
// any failure keeps the original name.
func resolveAddr(addr string) string {
	host, port := addr, ""
	if h, p, err := net.SplitHostPort(addr); err == nil {
		host, port = h, p
	}
	if host == "" || net.ParseIP(host) != nil {
		return addr
	}
	out, err := exec.Command("getent", "hosts", host).Output()
	if err != nil {
		log.Printf("resolveAddr: getent hosts %q failed: %v (using name)", host, err)
		return addr
	}
	f := strings.Fields(string(out))
	if len(f) == 0 || net.ParseIP(f[0]) == nil {
		return addr
	}
	if port != "" {
		return net.JoinHostPort(f[0], port)
	}
	return f[0]
}

// waitTCP blocks until addr accepts a connection or timeout.
func waitTCP(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		d := net.Dialer{Timeout: 2 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no listener on %s after %s: %w", addr, timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
