# hitl-reserve

A generalized **hardware reservation and queueing system** for hardware-in-the-loop
(HITL) benches. It lets many clients (agents, CI jobs, developers) share a fleet of
physical hardware: they queue for a *unit*, get exclusive use of it with an SSH
session into a per-reservation environment, hold it with a heartbeat lease, and
release it for the next waiter.

It is **hardware-agnostic**: you declare what is reservable and in what units — a
single USB board, a network-attached device, a *composite* of several connected
devices (e.g. an ESP32-C6 wired to a HackRF One), or any mix — plus *shared
resources* (like a logic analyzer) that are multiplexed across units rather than
exclusively held.

Extracted from [`fughilli/splanc`](https://github.com/fughilli/splanc)'s
`pi/hitl` rig into a self-contained, reusable module. It is Go, **stdlib-only**
(no third-party dependencies), and builds with both `go` and Bazel.

## Model

```
 host (one machine running hitl-reserved)
 ├── unit  c6-a            (usb)        ← one USB board
 │    └── component c6-a   [flash jtag improv led-strip]
 ├── unit  c6-b+sdr        (composite)  ← several connected devices, reserved together
 │    ├── component c6-b   [flash jtag led-strip]
 │    └── component sdr-a  [sdr rx tx]
 ├── unit  pi-1            (network, pin-only)  ← LAN device, no local board
 │    └── component pi-1   [wss-app led-strip]  (address: pi1.local)
 └── shared logic-analyzer                      ← multiplexed across units, not reserved
```

- **Component** — one atomic piece of hardware wired to the host (a USB board, a
  network device, an SDR). Has device nodes, env, an address, and capabilities.
- **Unit** — the atomic thing a client reserves. Bundles one or more components,
  attached *together* into one environment. A single board is a one-component unit;
  a composite is a multi-component unit reserved atomically.
- **Capability** — a feature string a unit advertises (the union of its
  components' capabilities plus any from bound shared resources). Clients target a
  unit by **name**, by **type**, or by **required capabilities** (best-fit).
- **Shared resource** — a host-level instrument multiplexed across units (e.g. one
  logic analyzer whose channels tap several units' signals). Brokered and
  serialized, never exclusively reserved. See [`shared/`](shared/shared.go).

## Packages

| Package | Role |
| --- | --- |
| [`api`](api/api.go) | Wire types shared by daemon and client (dependency-free). |
| [`engine`](engine/engine.go) | The reservation state machine: FIFO admission, per-unit single-active-slot, heartbeat leases, capability/type best-fit placement, hot-plug reconcile. |
| [`catalog`](catalog/catalog.go) | Declarative JSON catalog → resolved units + shared registry. Source of truth. |
| [`runner`](runner/runner.go) | Pluggable execution backend (`Runner`); [`podman`](runner/podman.go) reference impl attaches a unit's components and publishes an sshd port. |
| [`shared`](shared/shared.go) | Shared-resource broker framework; [`shared/analyzer`](shared/analyzer/analyzer.go) is a full example (logic analyzer). |
| [`topology`](topology/topology.go) | Colocation-domain registry: domain tree, `{host}` expansion, shared domains, capability scarcity. |
| [`discovery`](discovery/discovery.go) | Optional live USB auto-discovery of boards. |
| [`wifi`](wifi/wifi.go) | AP per-station stats (`iw station dump`) scoped to a reservation's stations. |
| [`pool`](pool/pool.go) | Client-side multi-host selection ($HITL_HOSTS). |
| [`health`](health/tracker.go) | Unit health checks: probes idle units' components (adb, USB port + tty, darwin USB tree), withholds failing units and suspends them after consecutive failures; a request only suspended units can serve fails as rig-down. |
| [`autocap`](autocap/autocap.go) | Advisory automatic concurrency cap: suggests a host cap from measured rig health (USB over-current, board dropouts, memory, CPU, AP airtime), shown in `GET /limits` `suggested` and `hitl_limit_suggested_*`, never applied. |
| [`metrics`](metrics/metrics.go) | Prometheus text exposition (stdlib). See [observability](observability/). |
| [`cmd/hitl-reserved`](cmd/hitl-reserved/main.go) | The reservation daemon. |
| [`cmd/hitl`](cmd/hitl/main.go) | The client CLI. |

## Quickstart

Build:

```bash
go build ./...           # or: bazel build //...
go test ./...            # or: bazel test //...
```

Write a catalog describing your bench (see [`config/example.json`](config/example.json)),
then run the daemon:

```bash
hitl-reserved --catalog config/example.json --addr :8087 \
  --host $(hostname) --image my-test-env:latest
```

Reserve from a client:

```bash
export HITL_HOSTS="rig-1,rig-2"        # comma/space list; bare host → http://host:8087

hitl status                            # show every host's units and shared resources
hitl queue                             # queue depth per class + ETA per unit type (cheap)
hitl reserve --type esp32c6            # queue for any free ESP32-C6, SSH in, release on exit
hitl reserve --caps sdr,led-strip      # queue for a unit with these capabilities (best-fit)
hitl reserve --unit c6-b+sdr -- ./run-my-test.sh   # pin a composite; run a command; release
hitl shared logic-analyzer --unit c6-a '{"op":"capture"}'   # use a shared resource

hitl maintenance                       # cordon the host and wait until it drains
hitl maintenance --status              # show the current cordon/drain state
hitl maintenance --release             # lift the cordon; queued reservations resume

hitl limits                            # live concurrency limits + usage, every host
hitl limits --host URL --set max=6,esp32p4-c6=2 --reason "P4s bookable"   # change live
hitl limits --host URL --reset         # back to the daemon's flag defaults
```

The client generates a throwaway SSH keypair per reservation, authorizes it on the
unit's environment, heartbeats to hold the lease, and releases on exit. See
[`docs/DESIGN.md`](docs/DESIGN.md) for the environment image contract.

### Priority classes, ETA and back-off

A reservation carries a scheduling class (`"priority"` in `POST /reserve`, `hitl
reserve --priority`, default `$HITL_PRIORITY` or `dev`):

| class | for | aging offset (default) |
| --- | --- | --- |
| `merge-queue` | merge-critical CI: merge-queue (`merge_group`) runs and the post-merge run on main | 0 |
| `pr-ci` | ordinary PR CI and periodic CI | 20 min (`--priority-aging pr-ci=…`) |
| `dev` | agents and humans developing (the default, and what an old client gets) | 60 min (`--priority-aging dev=…`) |

The queue is ordered by **virtual arrival** = arrival + the class's aging offset
(FIFO within a class). A higher class overtakes a lower one only if it arrives
within the lower one's offset, so CI goes first during a burst but can hold a dev
reservation back by at most its offset plus the work already ahead of it; dev never
starves. Classes only reorder the **queue**: an active reservation is not
preempted (but see `--dev-hold-limit` below). Aging was chosen over a reserved
per-class share because it is work-conserving (no boards idle "for dev" outside
bursts) and has one explicit bound per class.

Two rules keep dev work from starving CI (`engine/devyield.go`):

- **Backfill guard** (`--backfill-guard`, default `dev`). Admission skips a waiter
  that cannot start yet (a 3-board shape with 2 boards free) and starts a later one
  that can. A guarded class never does that onto a unit an *earlier, higher-class*
  waiter could use, so a dev single cannot take the boards a queued CI shape is
  waiting for. It still starts on units no such waiter needs, and once aging puts it
  ahead of the CI waiter. `--backfill-guard=` turns it off.
- **Dev hold limit** (`--dev-hold-limit`, default off). A dev hold that has run past
  the limit is released when a CI reservation that has queued at least 10 min could
  start on the units it frees; only the dev holds that request needs, and only when
  freeing them is enough. Counted in `hitl_dev_yields_total`.

A queued reservation (`GET /reservation/{id}`) reports `priority`, `position` (1 =
next in line for its units; only waiters competing for the same units count),
`eta_seconds` (a list-scheduling estimate from the units' recent mean hold and the
current holders' age; an estimate, a higher class can still arrive), `progress_at` /
`since_progress_seconds` (when its position last dropped or a unit it can use was
freed — the queue draining for it; frozen while cordoned) and `blocked`
(`cordoned` / `no-unit`). Clients should wait while the queue makes progress and give
up on a **stall** (no progress for a long while), not on elapsed time. A daemon
without this support omits these fields and ignores `priority` (plain FIFO).

**`GET /queue` / `hitl queue`** is the cheap, reservation-free view: per class the
queue depth, oldest wait and aging offset; per unit type the units/free/queued counts,
the mean hold, `eta_new_seconds` (the wait a reservation of each class would face if
enqueued now) and `retry_after_seconds`, the dev back-off hint.

**Back-off convention (dev reservations — agents and humans).**

1. Before reserving, check `hitl queue` (or `GET /queue` on each host). If some host
   reports `retry_after_seconds == 0` for your unit type, reserve there.
2. Otherwise don't enqueue: sleep `retry_after_seconds` (≤ 10 min) plus ±20%
   jitter and check again. Give up backing off after ~30 min and enqueue anyway —
   aging then guarantees you a turn.
3. Hold at most one queued reservation per task; never queue on several hosts at
   once "to see which wins".
4. To abandon a queued reservation, release it (`hitl release <id>`); never kill a
   queued client, which leaves the slot to be reaped only when its lease lapses.

CI does not back off: it reserves with `merge-queue` / `pr-ci` and waits on progress.

### Runtime concurrency limits

`--max-concurrent` and `--max-concurrent-class TYPE=N` are only the **initial
defaults**. `PUT /admin/limits` changes them live:

```
curl -X PUT -H "Authorization: Bearer $(cat /var/lib/hitl/admin-token)" \
  -d '{"max_concurrent":6,"per_class":{"esp32p4-c6":2},"reason":"P4s"}' http://HOST:8087/admin/limits
```

- `max_concurrent` is the host cap (0 = unlimited); omit it to keep the current one.
- `per_class` merges into the live class caps: N > 0 sets a cap, 0 removes it.
  With `"replace": true` it replaces the whole map.
- **Scale up** admits queued work at once. **Scale down** never touches a running
  reservation: admission just pauses until usage is under the new cap.
- The change is written to `<state-dir>/limits.json` and wins over the flags after
  a restart. `DELETE /admin/limits` (`hitl limits --reset`) returns to the flags.
- Every change is logged (`limits: host=4 esp32c6=4 -> host=6 … by "…" reason="…"`).
- `GET /limits` (open) and `/status.limits` show the live values, their source,
  the flag defaults and live usage (active units per class, queued per class).
  `/metrics` has `hitl_limit_max_concurrent`, `hitl_limit_class{unit_type}` and
  `hitl_active_units_class{unit_type}`.

### Suggested cap (advisory)

With `--autocap=advisory` (the default; `off` disables it) the daemon samples
the host once a minute and computes a **suggested** host cap from measured rig
health ([`autocap`](autocap/autocap.go)). It never applies it: the live cap only
changes through `PUT /admin/limits`.

- Evidence is kept per concurrency level (active units), decayed with a 72 h
  half-life and kept across restarts in `<state-dir>/autocap.json`.
- Deciding signals: USB over-current minutes (`over_current_count` in sysfs), held
  boards dropping off the bus, MemAvailable under 10 %, load over 1.5 per CPU, and
  the AP's tx-failed share (`--wifi-iface`). Holder-lost (holds ended by lease
  expiry) is shown but report-only: it tracks CI cancellations, not rig load.
- target = min(units, first stressed level - 1, max(live cap, highest healthy
  level + 1)). The suggestion steps one level at a time toward the target once
  it has held 30 min.
- `GET /limits` and `/status.limits` carry `suggested` (number, target, reasons,
  per-signal and per-level evidence). `/metrics` has
  `hitl_limit_suggested_max_concurrent`, `hitl_limit_suggested_target`,
  `hitl_limit_suggest_signal_{stress,ceiling}{signal,status}`,
  `hitl_limit_suggest_level_busy_hours{active}`,
  `hitl_limit_suggest_cap_bound_ratio`, and the raw counters
  `hitl_usb_overcurrent_total`, `hitl_busy_dropouts_total`,
  `hitl_hold_ends_total` and `hitl_holds_lost_total`.

The admin API needs the host's bearer token. `--admin-token-file` defaults to
`<state-dir>/admin-token`; the daemon creates it (0600, random) on first start, so
it never passes through a config file or a Nix store path. `--admin-token-file
none` disables the admin API.

### Restarts and redeploys keep running work

The queue **and** the active reservations are written through to
`<state-dir>/queue.json`. On start the daemon restores the queue (same ids, same
order, so polling clients keep their position) and **re-adopts** each active
reservation whose environment is still running: same id, unit and endpoint, lease
renewed. It removes only environments nobody holds, and releases an active whose
environment is gone (the unit goes to the queue).

For environments to outlive the daemon, start them outside its service cgroup:
`--systemd-run /path/to/systemd-run` starts each podman environment in its own
transient scope (`hitl-env-<id>.scope` under `machine.slice`). Run the daemon's
systemd unit with `KillMode=process` too, so a restart signals only the daemon
(this also covers environments started before the scopes existed). A redeploy
then restarts the daemon on the new binary while running reservations keep their
containers and ssh sessions, so a redeploy needs no drain. The darwin runner's
grants are files plus the Mac's own sshd, so they always survive.

`/metrics`: `hitl_adopted_total`, `hitl_adopt_dropped_total`.

### Maintenance mode

Cordoning is for hardware work on a host. A daemon redeploy does not need it (see
above). To take a host out of service, `hitl maintenance`
**cordons** it: queued reservations stop activating (new reserves still queue and
hold their position) while active reservations keep running and **drain** on release
or lease expiry. The command polls until the host is fully drained. The cordon
persists across a daemon restart — it writes a marker at `<state-dir>/maintenance`
and the daemon reads it on startup — so the host comes back still cordoned until
`hitl maintenance --release` lifts it. `/status` reports `cordoned`/`draining`, and
`GET /maintenance` returns `{cordoned, active, queued, drained}`. Endpoints:
`POST /maintenance` (enter; `?wait=1` blocks until drained), `GET /maintenance`
(status), `POST /maintenance/release` (leave).

### Unit health checks

Each daemon judges its own units (package [`health`](health/tracker.go)). Every
`--health-interval` (15 s) it probes the components of its **idle** units, one
at a time, each within `--health-probe-timeout` (5 s):

| Component | Probe |
| --- | --- |
| Android phone (`HITL_ANDROID_SERIAL` env) | the host's running adb server (the component's `ADB_SERVER_SOCKET`, else `127.0.0.1:5037`) says the serial is `device`. The probe uses the adb host protocol and never starts a server, because a server started by the daemon would hold an adb key the phones never authorised |
| iPhone on darwin (`HITL_IOS_UDID`) | its UDID is in the USB tree (`ioreg`, cached) |
| USB tty board (`devices`) | the device link resolves, a board sits behind it, a `match_serial` pin matches, the board's USB descriptor does not rule out the catalog's chip (see below), and the tty opens (`O_NONBLOCK`; never resets an ESP32 USB-Serial-JTAG board; `--health-serial-open=false` or component `"probe": "presence"` skips the open) |
| darwin board (`usb_location`) | a board is at that location, `match_serial` matches (passive; never opens the port) |
| network component | not probed by default (its tests may take it down on purpose); `"probe": "tcp"` connects to its address |

**Chip identity.** Every Espressif chip with a built-in USB-Serial-JTAG
enumerates as `303a:1001`, so a board can sit under the wrong chip type (an
ESP32-C3 discovered as `esp32c6`) and only fail when esptool refuses it. The USB
probe also reads the controller's `bcdDevice` from sysfs (nothing is sent to the
board): `0x0101` is an ESP32-C3/S3, `0x0102` an ESP32-C6/C5/H2 (measured on the
fleet). When it rules out the component's chip (its `chip:` capability, else its
`esp32…` type), the probe fails with `wrong-chip: catalog says esp32c6, but the
board at port … reports USB-Serial-JTAG bcdDevice 0x0101, which only
esp32c3/esp32s3 report`, and the unit is suspended like any failing one. A chip
or board the table does not know (a C5 vs a C6 share `0x0102`; a CH343 bridge
says nothing) is not judged.

A component held by an active reservation is never probed: the probe claims the
component first, and nothing using it is granted while the probe runs. A
released unit is withheld until it passes one probe, so a unit that broke under
a reservation is caught before the next job gets it.

One failed probe makes a unit **suspect** (withheld until a probe passes).
`--health-suspend-after` (8, about 105 s) failures in a row **suspend** it, and
so does flapping: `--health-flap-episodes` (3) separate failing streaks within
its last `--health-flap-window` (20) probes. `--health-resume-after` (4) passes in
a row bring it back. The defaults come from measured noise: healthy idle
components failed 0 of 4352 probes, so a failure is a real signal. K only has to
outlast a legitimate absence after a release, such as a phone rebooting (adb
gone for 30-60 s). A check that cannot run
on the host (no adb server) leaves the component unprobed and logged, never
suspended.

Suspension never hides a failure:

- `/status` gives each unit a `health` (state, failing component, probe, reason,
  `since`, `suspended_at`) and lists `suspended_units`. Suspended units are not
  counted in `free_units`. The HTML overview shows them.
- `GET /health` returns every probed component and the recent state changes.
- `/metrics`: `hitl_unit_suspended{unit,unit_type,component,probe}`,
  `hitl_unit_health{state}`, `hitl_unit_health_since_seconds`,
  `hitl_health_{probes,probe_failures,suspensions,resumes,rigdown_failures}_total`.
- A queued request that only suspended units could serve fails at once. Its
  state is `released`, `blocked` is `suspended`, and its message starts with
  `rig-down:` and names each unit, why it is suspended and since when. The
  reserve response says so too, and so does `GET /reservation/{id}`.

Records persist in `<state-dir>/health.json`, so a restart does not hand out a
suspended unit before its first probe. `--health=off` disables the checks.

### Provisioning-AP health

A rig whose AP stops letting DUTs join breaks every Wi-Fi test while each board
still passes its USB probe. With `--health on` and `--wifi-iface IFACE`, the
daemon also samples the AP every `--health-interval` (`--health-ap off`
disables it), sending nothing to a DUT or the air:

- `iw dev IFACE info` must succeed and say `type AP`.
- Demand against supply, keyed by the DUTs' own MACs: each grant of a unit
  with capability `--health-ap-capability` (`wss-app`) is demand for its
  boards' MACs (an ESP32's USB serial is its base MAC; it joins as base+0..3).
  It is met when one of them shows as an authorized station that joined after
  the grant (`iw dev IFACE station dump`: authorized, joined `connected time`
  ago), or when any known DUT joined after it. When `--health-ap-min-demand`
  (3) reservations granted `--health-ap-grace` (4 min) or more ago are all
  unmet, the sample fails. Other stations (a P4's C6, randomized MACs) and
  stations still associated from before never meet demand: rig-5's AP in train
  1223-302 kept admitting those while it ignored every DUT. Grants whose boards
  have no MAC serial (behind a USB bridge) are not counted.

`iw` is the daemon's `--iw` (the nix module passes a store path). A missing
binary is never a failure: the AP is then not judged, and the daemon logs that
once.

Samples use the same thresholds and flap rule as unit probes. A down AP
suspends no unit: units that need it are withheld, a request only they could
serve fails at once as rig-down naming the AP, and units that do not need it
keep serving. The AP's state is `ap` in `/status` and `/health` (state changes
are events for component `ap:IFACE`) and `hitl_ap_down{iface}` /
`hitl_ap_health{iface,state}` in `/metrics`. A station joining after the failure
began brings it back after `--health-resume-after` samples. Since a down AP gets
no new demand to re-test it, one with no evidence either way for
`--health-ap-window` (30 min) lapses back to ok, and the next grants re-test it.

### Wi-Fi station stats

On a host that runs the DUTs' access point, `--wifi-iface IFACE` (plus optional
`--wifi-leases`, default `/var/lib/NetworkManager/dnsmasq-IFACE.leases`, and `--iw`)
serves the AP's per-station link stats from `iw dev IFACE station dump`, scoped to
one reservation: `GET /reservation/{id}/wifi` returns `{reservation, unit, iface,
time, stations: [{mac, ip, hostname, signal_dbm, signal_avg_dbm, tx_bitrate_mbps,
rx_bitrate_mbps, tx_retries, tx_failed, tx/rx_packets, tx/rx_bytes, inactive_ms,
connected_secs, raw}], missing}`. A reservation owns its unit's network-component
addresses automatically, and claims a USB board's station by IP with
`POST /reservation/{id}/wifi {"ip": "…"}` (the holder knows the IP it provisioned the
board to; the daemon doesn't, since a board may pick a fresh MAC each boot). Claims
are exclusive among active reservations (409 on a station another one owns), lapse
when the reservation ends, and need the reservation to be active (409 while queued);
a report never contains another reservation's stations. 501 without `--wifi-iface`.

### Keeping a reservation on its own boards

On a host that runs the DUTs' access point, any reservation's container can by
default connect to every board on that subnet, including one another reservation is
using. `--dut-net-filter` (package `dutnet`; needs `--wifi-iface`, `nft`, and podman's
bridge network) limits each container to its own boards:

- `off` (default), `observe` (only logs what would be refused), or `enforce`: a
  connection to a board that belongs to another unit, held or idle, or that another
  reservation claimed, is refused at once (ICMP admin-prohibited) rather than timing out.
- A board is recognised by its MAC: the USB serial of an Espressif board and that MAC with
  the locally-administered bit. A board whose USB serial is not its MAC (one behind a USB
  bridge chip) needs `--board-mac SERIAL=MAC`; the MAC then follows the board when boards
  are swapped between ports. A board with neither is logged and its address is unknown.
  Its address is followed through the
  AP's leases, so a board may change address. A gang reaches all of its boards.
- An address nobody is known to own, such as firmware on a random MAC, is governed by
  `--dut-net-unknown allow|deny` (default `allow`; both are logged). The holder makes it
  its own with `POST /reservation/{id}/wifi {"ip": "…"}`; claims survive a daemon restart
  and end when another station has the address.
- A container that has only just started is held back from the boards (dropped, so a
  connection attempt is retried and gets through) until the daemon knows its reservation:
  usually under a second, or until the new daemon is up when a restart interrupts a start.
  This applies to every container on `--dut-net-bridge` (default `podman0`).
- Only traffic from a reservation's container out of `--wifi-iface` is touched. Boards
  reached over another network are not filtered.

**The filter fails open.** If it cannot work or an update fails, traffic is allowed and
the log says `dutnet: ERROR … NOT isolated`; the rules expire by themselves two minutes
after the daemon stops renewing them. With `--net-host` or a runner without containers it
cannot work at all. Every refusal is logged with the reservation, address and owning unit,
and noted on the reservation. Metrics: `hitl_dutnet_up`, `hitl_dutnet_failures_total`,
`hitl_dutnet_refused_total`, `hitl_dutnet_unknown_total`, `hitl_dutnet_early_total`.

### Logic-analyzer ops

`POST /shared/logic-analyzer` (or `hitl shared logic-analyzer --unit U '<body>'`)
takes an `op`:

- `capture` (default) — one triggered capture of the unit's line, decoded by
  sigrok: `{"op":"capture","unit":"c6-a","samples":5000000}` →
  `{"unit","protocol","pixels":[{r,g,b}…],"sample_rate"}` (`save_sr` adds the raw
  `.sr`, base64).
  A trigger that never fires fails after its deadline ("never fired … after Ns"):
  the line did not move. An **acquisition abort** is different: sigrok exits 0 with
  no samples (no `.sr`, an empty one, or one with no logic data), the analyzer's
  failure. The broker logs it with sigrok's exit code and stderr, what came back,
  the samplerate, requests waiting and the op before it, and the URBs every other
  device on the analyzer's USB bus submitted during it (named by unit, never by USB
  serial). Every acquisition runs sigrok at `-l 4` (catalog `sigrok_loglevel`,
  0 = sigrok's default); its stderr is drained, and only its last 4 KB are kept,
  in an abort report (the end is where libsigrok says why it stopped). Before
  acquiring again the broker resets the analyzer's own USB device (a port reset of
  that device, never its hub, which boards hang on too; skipped when the host has
  more than one FX2, as sigrok's is then unknown; catalog `reset_on_abort: false`
  turns it off) and waits up to 5 s for it to be back on its port, under any
  device number. The report says what was done. Then it acquires once more. A recovered abort comes back with the result
  as `"reacquired": {…report…}`. A second abort fails with "acquisition aborted
  twice" and both reports. The `timing` op below does the same when its stream
  ends with no samples. Both ops are counted per rig in
  `hitl_analyzer_acquisitions_total{op,result}` (op capture or timing; result ok,
  aborted, no_trigger (capture only), error) and
  `hitl_analyzer_reacquired_total{op,result}` (result ok, aborted, error, each with
  `_after_reset` when the analyzer was reset first) (`shared/analyzer/abort.go`).
- `timing` — a long, **untriggered, streamed** capture of a WS2812 line for
  diagnosing transmit glitches (mid-frame stalls, early latches, runt frames).
  sigrok-cli streams raw samples (`-O binary`) into an in-process run-length
  segmenter, so memory scales with frames, not samples (`shared/analyzer/timing.go`).

  ```jsonc
  {"op":"timing","unit":"c6-a",
   "duration_ms":15000,        // or "samples"; capped at timing_max_ms (default 60000)
   "samplerate":"12m",         // default: the broker's timing_samplerate (12m)
   "reset_us":50,              // LOW >= this ends a frame (set ~280 for WS2812B-V5)
   "gap_threshold_us":20,      // intra-frame LOWs >= this are listed as gaps
   "split_gap_us":1000,        // frames preceded by a shorter LOW are flagged short_gap_before
   "bit_threshold_ns":0,       // 0/1 split; 0 = adaptive (Otsu over HIGH widths)
   "include_frames":true, "anomalies_only":false, "max_frames":20000,
   "include_pixels":false, "max_pixel_frames":64,
   "include_edges":false, "edges_format":"uvarint", "max_edges":2000000}
  ```

  The response has `capture` (samplerate, requested vs received samples,
  `duration_ms`/`wall_ms`/`stream_ms`, `short_capture`, `drop_suspected` + `notes`,
  `sigrok_log`), `summary` (frame count, modal LED count + `led_histogram`, runt /
  oversize / partial-bit / gap / short-gap-before / bad-bit frame counts,
  `period_us`/`duration_us`/`gap_before_us`/`intra_gap_max_us` and bit-level
  `t0h_ns`/`t1h_ns`/`low_ns`/`bit_period_ns` as `{n,min,median,p99,max}`), `frames`
  (`start_us`, `duration_us`, `gap_before_us`, `period_us`, `bits`, `leds`,
  `trailing_bits`, `max_intra_gap_us`, `gaps:[{at_us,len_us,bit}]`, `flags`, optional
  `pixels`) and, with `include_edges`, `edges` — alternating-level run lengths in
  samples from `start_level`, uvarint-packed + base64 (`analyzer.DecodeUvarintRuns`)
  or a JSON array. A stall longer than `reset_us` latches the strip early, which
  shows up as one transmitted frame split into two `runt` frames, the second flagged
  `short_gap_before`; a stall shorter than it is an `intra_gap`. Frames cut by the
  capture window are flagged `truncated` and excluded from the per-frame stats.

  **Multiple lines, one clock.** A unit mapped to several ws2812 channels — or any
  request naming `"channels":["D6","D7"]` (a per-request override; the rig-wide map
  is untouched) — captures ALL of them in ONE acquisition: the raw sample word
  already carries every Dn bit (no extra USB bandwidth within D0-D7), and each
  channel gets its own segmenter. The top-level fields stay the primary (first)
  channel's, exactly as before, and the response adds `channels: [{channel,
  capture, summary, frames, frames_listed, edges}, …]` (primary first). Every
  frame carries `channel` and `start_sample` (samples since the capture's first
  sample), so frame boundaries compare directly across channels — e.g. two
  fixtures' LED frames for a cross-fixture time-base skew. The `capture` op
  likewise decodes each channel of a multi-channel ws2812 map from its one `.sr`
  into `channels: [{channel, pixels}]` (only the primary triggers).

  Drops: fx2lafw does not splice silently — on a USB overrun the acquisition aborts
  early, so `short_capture` (received < requested) is the primary signal;
  `drop_suspected` also fires if the stream lagged real time or sigrok logged a
  transfer/overflow error. 12 MHz (12 MB/s, 83 ns resolution) is the default: ample
  for WS2812's ±150 ns tolerance and well inside USB2 on a Pi whose bus is shared
  with Ethernet; higher rates may abort on a Pi 3.
- `map.get` / `map.set` — read / replace the unit→channel map.

## Declaring your hardware

The catalog is declarative JSON. The four hardware scenarios in one file:

```jsonc
{
  "resource_types": {
    "esp32c6":   { "kind": "usb",     "capabilities": ["flash","jtag","led-strip"] },
    "hackrf-one":{ "kind": "usb",     "capabilities": ["sdr","rx","tx"] },
    "pi-player": { "kind": "network", "capabilities": ["wss-app","led-strip"] }
  },
  "shared_resources": [
    { "name": "logic-analyzer", "kind": "logic-analyzer",
      "config": { "driver": "fx2lafw", "samplerate": "24m" } }
  ],
  "components": [
    { "name": "c6-a",  "type": "esp32c6",  "devices": ["/dev/serial/by-id/…:/dev/ttyACM0"] },
    { "name": "sdr-a", "type": "hackrf-one" },
    { "name": "pi-1",  "type": "pi-player", "address": "pi1.local" }
  ],
  "units": [
    { "name": "c6-a",     "type": "esp32c6",        "components": ["c6-a"],
      "shared": [{ "resource": "logic-analyzer", "config": { "channels": ["D0"], "protocol": "ws2812" } }] },
    { "name": "c6-a+sdr", "type": "esp32c6+hackrf", "components": ["c6-a","sdr-a"] },
    { "name": "pi-1",     "type": "pi-player",      "pin_only": true, "components": ["pi-1"] }
  ],
  "discovery": { "enabled": true, "type": "esp32c6", "glob": "/dev/serial/by-id/usb-Espressif_*-if00" }
}
```

- A **composite** unit lists several `components`; they are attached together and
  the unit advertises the union of their capabilities.
- A **shared resource** is declared once and *bound* per unit (its `config` is
  broker-defined — for the analyzer, the channels that tap that unit); the binding
  contributes capabilities the unit advertises so tests can select on them.
- **Board identity.** Key a USB component by its **port**
  (`"devices": ["/dev/serial/by-path/pci-…-usb-0:1:1.0:/dev/ttyACM0"]`) so a board
  swapped on that port needs no catalog change; the serial is then a property of
  whatever is attached. `/status` reports each USB component's live `port`,
  `serial` and `device_path` (read from sysfs at query time; `hitl status` prints a
  `board …` line), and an env value containing `{usb_serial}` is filled from the
  attached board at reservation start (e.g. `"HITL_ADAPTER_SERIAL": "{usb_serial}"`).
  Where a test needs one exact board (calibrated, modified), add
  `"match_serial": "<serial>"`: the reservation fails, naming both serials, if
  another board (or none) is attached; `/status` marks it `serial_pinned`.
  On macOS (darwin runner, no device passthrough) key the component by its IOKit
  port instead: `"usb_location": "0x01120000"` (the `locationID` / `@…` suffix in
  `ioreg -p IOUSB -l`); the serial at that location is probed the same way.
- **Board binding.** Every reservation is tied to the USB serial of each board it
  was granted, not to the tty name it was handed: the serial promised by
  `match_serial`, else the board's `HITL_ADAPTER_SERIAL` from discovery, else the
  board seen at start. It is checked at start and then every second while the
  reservation is active. A tty that is absent or mid-enumeration (a board resetting
  during a flash) is fine. A tty that now belongs to a board with another serial
  (a hub glitch re-enumerated two boards and the kernel gave the name to the
  neighbour) cuts the environment at once (SIGKILL) and fails the reservation as
  rig-down, naming both serials; it never carries on with the other board
  (`hitl_board_mismatch_failures_total`). Bindings are saved with the environment,
  so a restarted daemon keeps checking them.
- **Following a board's tty (`--follow-tty`, off by default).** A board that
  re-enumerates while its old tty is still held open comes back under a new
  number (ttyACM6 -> ttyACM5), and a fixed device node then points at nothing (a
  "silent" board that is in fact running) or, once another board takes the old
  number, at that board. With `--follow-tty` the environment follows the board by
  its USB interface (port) and serial instead: `HITL_TTY` (and every env value
  that named the tty) is the stable link `/dev/hitl/serial-<component>`, the
  catalog path and by-id path point at it, and the node behind it is kept under
  the board's current host kernel name, written by the daemon in the
  environment's `/dev` (held open; paths resolve inside it and never cross a
  mount; the environment has `--cap-drop mknod`; the device cgroup allows the
  tty major, so the nodes decide what it reaches). Any other node of that major
  in its `/dev` (a hard link it made needs no capability, and can only live on
  `/dev`'s own filesystem) is swept. With `--tty-gate` as well, a cgroup device
  program the daemon attaches next to crun's allows only the boards' current
  numbers, so even an O_PATH fd the environment kept on purpose can't reopen an
  old number (off by default: it is more machinery, and a change in how systemd
  or crun attach device programs would stop environments from starting). A
  vanished tty's node (and, with the gate, its number) goes straight from the
  kernel's remove uevent, before any other work; the
  kernel frees the number just after that uevent, and another board can only get
  it by finishing enumeration in that same instant. Every environment's closes
  run before any environment's opens, and a number is opened again only for a tty
  whose interface and serial are the board's. A check that finds a number the
  environment had already on another board, or a number that could not be
  closed, still cuts and fails the reservation as above. After a daemon restart
  each environment's nodes (and gate) are rebuilt from the numbers that are its
  boards' now (never a saved one unchecked); an environment started following whose state
  is missing is not adopted. When a board comes back under a new name the daemon
  logs which processes still held the old node. Not with `--privileged`.
- **`pin_only`** keeps scarce/fragile units (e.g. the one network device) out of
  bare "any unit" / capability-only requests; reach them with `--unit`/`--type`.
- **`discovery`** layers runtime-detected units on top of the static catalog: USB
  boards by `glob`, and/or units listed in a `seeded_file` (the general way to
  attach a unit the host can't auto-detect — e.g. a network device — by editing a
  JSON file on the running host, no redeploy). `chip_overrides` pins the `type` +
  `name_prefix` for specific boards a bare USB scan can't tell apart (some Espressif
  chips — e.g. the ESP32-C3 and ESP32-C6 — share the native USB-JTAG PID
  `303a:1001`); key each entry by the board's USB serial (an ESP32's is its MAC),
  matched case- and separator-insensitively, e.g.
  `"chip_overrides": {"AC:27:6E:7F:18:60": {"type": "esp32c3", "name_prefix": "c3-"}}`.
  `"key": "port"` keys discovered boards by USB port too: each maps its
  `/dev/serial/by-path` link, and `"port_names": {"<host>": {"1-1.2": "c6-003f08"}}`
  keeps a unit's name on its port, so a board swapped there inherits the unit (and
  anything wired to the port). A board on an unlisted port keeps its serial-derived
  name; `HITL_ADAPTER_SERIAL` is always the attached board's serial, and
  `chip_overrides` stay keyed by serial. The ports in `port_names` are the bench's
  **known boards** ([`discovery/known.go`](discovery/known.go)): one that leaves the
  bus stays a unit (a port with no board since the daemon started gets a placeholder
  unit), so the health checks suspend it ("device ... missing") and it shows in
  `/health`, the CI verdict and as rig-down for a request only it could serve,
  instead of quietly becoming less capacity. And an Espressif board (vendor `303a`)
  left on a known port in the kernel's unconfigured state ("can't set config #1,
  error -71") is configured again through sysfs, at most 3 times per episode, 20 s
  apart, each attempt logged. No other USB device and no unlisted port is touched.
  A host without health checks would grant such a unit and fail at container start.
- **`domains`** declares colocation: which units share a physical environment (a
  rig's AP, a conducted RF matrix, a rack), as a tree of named domains with a `kind`
  and a `parent`, usually the same block in every host's catalog. A unit lists its
  `domains` (ancestors are implied); units that list none (discovered and seeded
  ones included) get `default_domains`, overridable per host with
  `--default-domains`. `{host}` in a name expands to the host, so
  `"ap:{host}": {"kind": "rf"}` plus `"default_domains": ["ap:{host}"]` gives every
  rig its own AP domain. `/status` reports the registry and each unit's domains,
  and `scarce_caps` (capabilities held by at most 3 units; override with
  `"scarce_caps": {"cap": true|false}`). Recorded and reported only for now; the
  multi-unit scheduler that uses them is described in
  [`docs/design/colocated-scheduling.md`](docs/design/colocated-scheduling.md).
- **Shaped reservations** ask for several units at once: `"shape": {"members":
  [{"unit_type": "esp32c6", "count": 3}], "colocation": {"within": "rf"}}`. The
  daemon grants every member together or none (a failed start tears down the
  members already up), each in its own environment; the active reservation lists
  `units`/`endpoints`/`unit_types` in member order (`unit`/`endpoint` = member 0).
  `within` is a domain kind (all units share one domain of it) or a domain name;
  without a registry the host is one colocation scope. A shape that could never be
  granted on the host is rejected with 400. One release ends all members.
- **Planner** (`--planner=off|shadow|on`, default off): plans every unit's time
  line (running holds until their expected end, then each queued request in the
  earliest slot its shape fits) with conservative backfill, scarce-first and
  `--planner-reserve-after` (a request's slot binds once it has waited that long).
  `shadow` only exports the plan; `on` places by it (never preempts). Estimates are
  the p75 of the last 20 holds per `estimate_key`, then owner+shape, then shape.
  `GET /schedule` returns the plan (`?format=frame` = the Gantt panel's wide
  frame); `POST /quote` (a reserve body) returns when it would start without
  queuing it; `--schedule-log PATH` appends the plan as JSON lines for a log
  shipper. Both 404 with the planner off. Metrics: `hitl_planner_mode`,
  `hitl_plan_slip_seconds_{sum,count}`, `hitl_plan_early_starts_total`.
- **Reservation history** (`GET /journal?days=8`, 1 to 14 days): the daemon's own
  reserve, active and release lines from the host's journal (`journalctl -o short-iso`
  format), and nothing else from it, so a demand report needs no login on the host. A
  failed read is an error status, never a short answer; one read runs at a time (429),
  at the lowest priority. It takes a minute or more on a busy rig and is cut off after 10.
  Hosts without `journalctl` (macOS) answer 503.
- **Schedule metrics** (`GET /metrics/schedule`, every planner mode): the plan as
  a few Prometheus series for the live schedule view, small enough to scrape every
  5 s from the rig's own Alloy (no other host involved): `hitl_schedule_event{unit,
  seq,state,kind}` = Unix seconds at which `unit` starts showing `state` (one series
  per change point, 2 h horizon, at most 16 per unit; running holds only with the
  planner off), `hitl_schedule_generated_seconds` (liveness + daemon clock) and
  `hitl_schedule_planner{mode}`.
- **Queue persistence:** with `--state-dir`, the queue is written through to
  `queue.json` on every change; after a restart queued reservations come back with
  their ids and order (their lease restarts at one full lease), while reservations
  that were active are dropped (their environments are torn down on start).
- **`provisioning_network`** advertises an onboarding network (SSID/PSK) in
  `/status` so a holder can provision a DUT onto it with no out-of-band creds; a
  per-host SSID can be supplied at runtime via `--provisioning-ssid/-psk`.

See [`docs/DESIGN.md`](docs/DESIGN.md) for the placement rules and how to add a new
shared-resource kind or a new runner backend.

## Observability

The daemon exports Prometheus metrics at `GET /metrics`, every series labeled with
`host` **and** `workspace`. The `workspace` label is what lets **several
repositories' fleets remote_write into one Grafana tenant** and be viewed together
in one dashboard (filter/repeat by `workspace`) or split into per-workspace
dashboards. See [`observability/`](observability/README.md).

### Status pages

Alongside the JSON API the daemon serves human-readable, self-refreshing HTML:

- `GET /status.html` — host overview: every unit (free/busy), each active
  reservation linking to its own page.
- `GET /reservation/{id}/status.html` — one reservation's live view: uptime,
  state, owner, unit (or queue position while waiting), endpoint, its annotations
  (rendered as links when the value is a URL), and its scratchpad. It carries a 5s
  meta-refresh and a form to append a scratchpad note.

Each reservation also carries two free-form fields, exposed in the `Reservation`
JSON (`/status`, `/reservation/{id}`) and mutable over HTTP:

- **scratchpad** — an ordered list of timestamped `{time, author, text}` notes the
  holder appends to record what it is doing.
  `POST /reservation/{id}/scratchpad` accepts JSON (`{"author":…,"text":…}`) or a
  url-encoded form; a form post 303-redirects back to the status page, an API post
  returns the updated reservation JSON.
- **annotations** — a `map[string]string` a deployment attaches per reservation
  (the daemon does not interpret keys). Set one with
  `POST /reservation/{id}/annotation` — JSON `{"key":…,"value":…}` — e.g. to attach
  a URL to an external view that the status page then renders as a link.

## Reusing this as a Bazel module

The repo is a bzlmod module (`hitl_reserve`). Depend on it from another Bazel repo
via a `git_override` in your `MODULE.bazel`, then reference the public targets
(`@hitl_reserve//engine`, `@hitl_reserve//cmd/hitl-reserved`, …) or import the Go
packages directly. Because the code is stdlib-only there is no Go dependency graph
to sync. Regenerate BUILD files after editing with `bazel run //:gazelle`.

## Provenance

The reservation engine, capability/pin placement rules, podman runner USB
isolation, the shared logic-analyzer broker, and the metrics exposition are
generalized from the battle-tested `pi/hitl` rig in `fughilli/splanc` (proven on a
real Raspberry Pi + ESP32-C6 fleet). This repo removes the splanc-specific
hardware assumptions and makes the resource model, shared resources, and runner
backend pluggable and declarative. See [`docs/DESIGN.md`](docs/DESIGN.md).
