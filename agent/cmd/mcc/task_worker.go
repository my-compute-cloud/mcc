package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/programtask"
)

func taskWorker(args []string) error {
	fs := flag.NewFlagSet("task-worker", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Handle one claim or recovery for a locally configured program target.")
		fs.PrintDefaults()
	}
	cloud := fs.String("cloud", config.DefaultCloud, "enrollment name")
	file := fs.String("config", "", "operator-controlled program target configuration")
	target := fs.String("target", "", "target name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *target == "" || *file == "" {
		return errors.New("specify --config FILE --target NAME [--cloud NAME]")
	}
	if err := config.CheckCloudName(*cloud); err != nil {
		return err
	}
	b, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var cfg struct {
		Targets map[string]programtask.Target `json:"targets"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	w, ok := cfg.Targets[*target]
	if !ok {
		return errors.New("target not in local allowlist")
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return programtask.Once(ctx, config.CloudDir(dir, *cloud), *target, w)
}
