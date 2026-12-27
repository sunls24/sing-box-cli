package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	tea "charm.land/bubbletea/v2"

	"github.com/sunls24/sing-box-cli/internal/cli"
	"github.com/sunls24/sing-box-cli/internal/client"
	"github.com/sunls24/sing-box-cli/internal/config"
	"github.com/sunls24/sing-box-cli/internal/ui"
)

var version = "dev"

func main() {
	opts, err := cli.ParseArgs(os.Args[1:])
	if err != nil {
		exitErr(err)
	}

	if opts.Help {
		defPath, _ := config.DefaultPath()
		cli.WriteUsage(os.Stdout, defPath)
		return
	}
	if opts.Version {
		fmt.Println("sb", resolveVersion())
		return
	}

	resolved, err := config.Load()
	if err != nil {
		exitErr(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(opts.Args) > 0 {
		runner := &cli.Runner{Out: os.Stdout, Dial: client.Dial}
		if err := runner.Run(ctx, resolved, opts); err != nil {
			exitErr(err)
		}
		return
	}

	if opts.JSON {
		exitErr(&cli.ExitError{Code: 2, Err: errors.New("-json 仅适用于子命令")})
	}
	if opts.Backend != "" {
		_, idx, err := cli.ResolveBackend(resolved, opts.Backend)
		if err != nil {
			exitErr(err)
		}
		resolved.Initial = idx
	}

	m := ui.NewModel(ctx, resolved, client.Dial)
	defer m.Close()

	if _, err := tea.NewProgram(m).Run(); err != nil {
		exitErr(err)
	}
}

func resolveVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

func exitErr(err error) {
	code := 1
	var ee *cli.ExitError
	if errors.As(err, &ee) && ee.Code != 0 {
		code = ee.Code
	}
	fmt.Fprintf(os.Stderr, "sb: %v\n", err)
	os.Exit(code)
}
