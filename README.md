# funcontrol

Config-driven hwmon PWM fan controller for Linux, written in Go. Born from
replacing a hand-rolled bash loop that had to work around real Super I/O
hardware bugs fan a certain famous fan daemon refuses to tolerate.

## Why not lm-sensors fancontrol?

Everything below is verified on real hardware (Nuvoton NCT6799D on a
Sapphire NITRO+ B850M, amdgpu RDNA4, k10temp):

- **Unstable hwmon enumeration.** `/sys/class/hwmon/hwmonN` indices shift
  across boots (amdgpu 1→2, nct6799 2→3, k10temp 3→4, all observed).
  fancontrol pins literal `hwmonN` paths and `ValidateDevices` dies. Here,
  chips are resolved **by name**, every start, and re-resolvable any time.
- **One fan, several sensors.** fancontrol's last-writer-wins means a
  max-of-two-sources (e.g. `max(CPU, case-air)`) is not expressible; here,
  each channel's sources are combined in config.
- **EBUSY on S3 resume.** After suspend, the nct6775 rejects every PWM
  write with `EBUSY` for minutes to hours (7512 consecutive errors,
  measured). fancontrol aborts on the first error — while running, its exit
  leaves the fans at the wrong speed; this actually happened. Here, EBUSY
  is logged once per episode and retried on the next tick.
- **Latched sensors.** After a bad S3 resume, the Super I/O latches dead
  diode pins at exactly **127°C** (127,000 m°C) — indistinguishable from the
  unconnected-AUXTIN repair value — and only a cold power cycle (PSU off
  ~30 s) clears it. A controller unprepared for that happily pins all fans
  at 255 PWM for hours. Here, sensors get plausibility limits: a sensor
  reading as wedged is **absent for that tick**, and channels keyed on it
  drop to their floor instead of reacting to a fake 127°C.
- **pwm_enable resets on resume.** Some Super I/Os reset `pwmN_enable` to
  0 (= full-on) on `S3` exit, while user daemons survive suspend untouched.
  Here, manual mode is re-asserted every tick, cheap and idempotent.

## Model

One tick (default every 2 s):

1. Re-assert `pwmN_enable=1` on configured outputs (if drifted).
2. Read sensors; each passes plausibility limits; if unreadable, the last
   valid reading substitutes until `stale_after` expires.
3. Each channel evaluates its sources' piecewise-linear curves, combines
   them (`max`/`min`), applies hysteresis hold, clamps to `floor`.
4. Writes the target PWM; `EBUSY` is retried the next tick, other errors
   are logged rate-limited.

Hysteresis (Noctua 5°C guidance): while a source's sensor is within
`hysteresis_mc` above its curve entry (or at/below it), that source may
only raise or hold the channel's target — killing the boost-loop sawtooth
pulsing without a separate direction state: the direction state IS the
sensor reading itself.

Every channel also gets an explicit `floor` — also the fallback when every
source is currently absent (or a floor is what a wedged sensor degrades
to). On daemon exit, outputs are set to 255 (`on_exit: full`, default),
not 0 — stopping the daemon on a hot machine is not a fan-off event.

## Config

Run `-probe` on a new machine to dump every chip, its `temp*_input` names
and `pwm*` files, then write YAML. See [example/config.yaml](example/config.yaml)
— a real single-GPU/gaming rig config with four channels, three sensors,
one max-of-two, and S3-wedge hardening.

```
sensors:
  systin:
    chip: nct6799
    temp: temp1_input
    plausibility_max_mc: 115000   # a latched 127°C after S3 means "absent"
channels:
  - name: rear
    combine: max
    floor: 72
    outputs: [{chip: nct6799, pwm: 1}]
    sources:
      - sensor: tctl
        curve: [[70000, 80], [90000, 255]]
        hysteresis_mc: 5000
      - sensor: systin
        curve: [[58000, 72], [90000, 255]]
```

Validate with `funcontrol -check /path/to/config.yaml` (strict: unknown
keys are errors), one pass with `funcontrol -once ...` (runs one tick &&
prints a JSON report of everything believed, without daemonizing).

## NixOS

```nix
# flake input
inputs.funcontrol.url = "github:71g3pf4c3/funcontrol";
```

```nix
# configuration
services.funcontrol = {
  enable = true;
  configFile = ./funcontrol.yaml; # or settings = { ... };
};
```

The unit is deliberately built to survive suspend/resume: it is not a
suspend unit, `Restart=on-failure`, `StateDirectory` for the daemon's
cache of the hold state (though a lost state file is harmless — worst case
the fans dip for one tick on the first re-converge).

## Install (non-Nix)

Static Go binary; requires read/write access to `/sys/class/hwmon/*`
(root, or dedicated udev permissions), YAML config path, execution.

```
go build ./cmd/funcontrol
funcontrol -probe
funcontrol -check config.yaml
funcontrol -config config.yaml
```

## Development

Tests: `go test ./...` (pure in-memory, no root, no real hwmon needed).
Hardware-specific behaviors (EBUSY, latch-at-127°C, pwm_enable drift) are
simulated with a tmpfs hwmon root. Formatting: `gofmt`.

## Status

v0.1.0 — the full behavior set of a hand-tuned bash production loop
(channel mapping max-of-two, 5°C hysteresis, EBUSY tolerance, latch
rejection, resume drift re-assert), unit-tested, deployed on a NixOS
machine, but field time is limited — treat as production-beta.
