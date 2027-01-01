// Package cli handles command-line arguments and output for firecracker-ci.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/service"
)

type command struct {
	path    string
	check   bool
	run     bool
	version bool
}

// Run executes the command and returns its exit status.
func Run(args []string, stdout, stderr io.Writer) int {
	var cmd command
	flags := flag.NewFlagSet("firecracker-ci", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(
		&cmd.path,
		"config",
		"config.yaml",
		"configuration file (implies --run unless checking)",
	)
	flags.BoolVar(&cmd.check, "check", false, "check YAML and routing without contacting GitHub")
	flags.BoolVar(&cmd.run, "run", false, "start the runner controller")
	flags.BoolVar(&cmd.version, "version", false, "print the build version")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n", flags.Arg(0))
		return 2
	}
	if flags.NFlag() == 0 {
		flags.Usage()
		return 0
	}
	if !cmd.valid(flags) {
		_, _ = fmt.Fprintln(stderr, "choose one of --run, --check or --version")
		return 2
	}
	if err := cmd.execute(stdout, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func (cmd command) valid(flags *flag.FlagSet) bool {
	if cmd.version {
		return flags.NFlag() == 1
	}
	if cmd.run || cmd.check {
		return cmd.run != cmd.check
	}
	// A disabled boolean mode on its own must never start the service.
	configOnly := false
	flags.Visit(func(f *flag.Flag) { configOnly = f.Name == "config" })
	return flags.NFlag() == 1 && configOnly
}

func (cmd command) execute(stdout, stderr io.Writer) error {
	if cmd.version {
		_, err := fmt.Fprintln(stdout, "firecracker-ci", version())
		return err
	}
	cfg, err := config.Load(cmd.path)
	if err != nil {
		return err
	}
	if cmd.check {
		_, err := fmt.Fprintf(stdout, "valid configuration: %d pools, %d host slots\n",
			len(cfg.Pools), cfg.HostMaxRunners)
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	return service.Run(ctx, cfg, service.Options{Logger: logger})
}

func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(devel)"
	}
	return info.Main.Version
}
