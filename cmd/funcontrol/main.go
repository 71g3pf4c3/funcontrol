// funcontrol: a config-driven hwmon PWM fan controller.
//
// Why not lm-sensors fancontrol (all verified on hardware):
//   - fancontrol pins literal hwmonN paths; boot enumeration shifts and
//     ValidateDevices dies — funcontrol resolves chips by NAME;
//   - fancontrol cannot aggregate two sensors per fan;
//   - fancontrol aborts on the first pwm write error — nct6775 returns
//     EBUSY for a while after every S3 resume — funcontrol waits it out.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/71g3pf4c3/funcontrol/internal/config"
	"github.com/71g3pf4c3/funcontrol/internal/control"
	"github.com/71g3pf4c3/funcontrol/internal/hwmon"
)

var version = "dev"

func main() {
	var (
		configPath = flag.String("config", "/etc/funcontrol/config.yaml", "path to YAML config")
		once       = flag.Bool("once", false, "run one control pass, print the result, exit (no daemon)")
		checkOnly  = flag.Bool("check", false, "validate config only")
		probe      = flag.Bool("probe", false, "list hwmon chips, temps and pwm files, exit")
		verbose    = flag.Bool("v", false, "debug logging")
		showVer    = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("funcontrol", version)
		return
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if *probe {
		infos, err := hwmon.New().Probe()
		if err != nil {
			fatal(log, "hwmon probe failed", err)
		}
		out, _ := json.MarshalIndent(infos, "", "  ")
		fmt.Println(string(out))
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal(log, "config invalid", err)
	}
	if *checkOnly {
		fmt.Printf("config OK: %d sensors, %d channels, interval %s\n",
			len(cfg.Sensors), len(cfg.Channels), cfg.Interval.Std())
		return
	}

	ctl := control.New(cfg, hwmon.New(), log)

	// Wait for chips: at boot, amdgpu binds late; do not exit, systemd
	// restart loops are noise, a wait loop is quiet.
	if err := ctl.Resolve(0); err != nil {
		fatal(log, "hwmon resolve failed", err)
	}

	if *once {
		ctl.Tick()
		out, err := json.MarshalIndent(ctl.Report(), "", "  ")
		if err != nil {
			fatal(log, "report failed", err)
		}
		fmt.Println(string(out))
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("funcontrol started",
		"version", version, "config", *configPath,
		"interval", cfg.Interval, "channels", len(cfg.Channels))
	if err := ctl.Run(ctx); err != nil {
		fatal(log, "loop failed", err)
	}
	ctl.OnExit()
	log.Info("funcontrol stopped")
}

func fatal(log *slog.Logger, msg string, err error) {
	log.Error(msg, "err", err)
	os.Exit(1)
}
