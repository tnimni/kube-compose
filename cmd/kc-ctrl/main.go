// Command kc-ctrl is the unprivileged kube-compose management pod. It serves
// Service DNS, L4/L7 proxying, Ingress, probes and CronJobs, configured only
// through the read-only file /etc/kc-ctrl/config/ctrl-config.json.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"

	"github.com/kube-compose/kube-compose/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "kc-ctrl:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fset := flag.NewFlagSet("kc-ctrl", flag.ContinueOnError)
	configPath := fset.String("config", ctrlv1.ConfigPath, "path to ctrl-config.json")
	showVersion := fset.Bool("version", false, "print version and exit")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("kc-ctrl", version.String())
		return nil
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := loadConfig(*configPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		log.Warn("config not found; waiting for configuration", "path", *configPath)
	case err != nil:
		return err
	default:
		log.Info("loaded config", "path", *configPath, "generation", cfg.Generation, "release", cfg.Release)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	log.Info("shutting down")
	return nil
}

func loadConfig(path string) (*ctrlv1.Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is an operator-supplied flag
	if err != nil {
		return nil, err
	}
	var cfg ctrlv1.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &cfg, nil
}
