package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/0maru/ghaset/internal/setup"
)

var version = "dev"

type setupFunc func(context.Context, setup.Options, io.Writer, io.Writer) error

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr, setup.Run))
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, apply setupFunc) int {
	var opts setup.Options
	var showVersion bool
	var messages bytes.Buffer
	flags := flag.NewFlagSet("ghaset", flag.ContinueOnError)
	flags.SetOutput(&messages)
	flags.StringVar(&opts.Org, "org", "", "GitHub organization login")
	flags.StringVar(&opts.Repo, "repo", "", "GitHub repository in OWNER/REPO form")
	flags.IntVar(&opts.Parallel, "parallel", 0, "Number of runner instances (required; 1-999)")
	flags.StringVar(&opts.Labels, "labels", "", "Additional comma-separated labels; inherited on rerun")
	flags.StringVar(&opts.RunnerGroup, "runner-group", "", "Existing organization runner group")
	flags.StringVar(&opts.NamePrefix, "name-prefix", "", "Runner name prefix; defaults to hostname")
	flags.StringVar(&opts.Root, "root", "", "Runner data directory; defaults to ~/ghaset-runners")
	flags.StringVar(&opts.RunnerVersion, "runner-version", "", "Initial runner package version; defaults to latest")
	flags.BoolVar(&opts.InstallDeps, "install-deps", false, "Run the official Linux OS dependency installer with sudo")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Show the plan without changes, subprocesses or network access")
	flags.BoolVar(&showVersion, "version", false, "Print the ghaset version")
	flags.Usage = func() {
		fmt.Fprint(&messages, `ghaset — GitHub Actions self-hosted runner setup

Usage:
  ghaset --org ORGANIZATION --parallel N [options]
  ghaset --repo OWNER/REPOSITORY --parallel N [options]

Examples:
  ghaset --org example-org --parallel 4
  ghaset --repo example-org/app --parallel 2 --labels frontend
  ghaset --org example-org --parallel 4 --dry-run

Run on the runner machine as a non-root user. Requires GitHub CLI (gh).
Linux uses systemd/sudo; macOS uses the user's LaunchAgent.
Authenticate with gh auth login or provide GH_TOKEN (including via op run).
Rerun the same target/root to resume or add capacity. Deletion is never automatic.

Options:
`)
		flags.PrintDefaults()
	}
	if len(args) == 0 {
		flags.Usage()
		fmt.Fprint(stdout, messages.String())
		return 0
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, messages.String())
			return 0
		}
		fmt.Fprint(stderr, messages.String())
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "ghaset: positional arguments are not supported; use --org or --repo")
		return 2
	}
	if showVersion {
		fmt.Fprintln(stdout, "ghaset "+buildVersion())
		return 0
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "labels" {
			opts.LabelsSet = true
		}
	})
	if err := apply(ctx, opts, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "ghaset:", err)
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "Interrupted. Completed registrations are retained; rerun with the same settings.")
			return 130
		}
		return 1
	}
	return 0
}

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}
