// Command devx 是 dev-tools-cli 的入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/cli"
	"github.com/Fracizz/dev-tools-cli/internal/modules"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// version 由 goreleaser / ldflags 注入。
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := profile.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n", err)
		return 1
	}

	store, err := record.Open(profile.Home(), cfg.Record.Enabled)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n", err)
		return 1
	}
	defer func() { _ = store.Close() }()

	reg := registry.New()
	a := app.New(reg, cfg, store, "cli")
	modules.RegisterAll(a, reg)

	return cli.Run(ctx, cli.Build(a, version))
}
