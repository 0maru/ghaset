package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/0maru/ghaset/internal/setup"
)

func TestInformationalFlagsDoNotRunSetup(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"--version"}, {"remove"}, {"remove", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := runCLI(context.Background(), args, &out, &errOut, commands{})
			if code != 0 || out.Len() == 0 || errOut.Len() != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
			}
		})
	}
}

func TestCLIForwardsSettingsAndExplicitEmptyLabels(t *testing.T) {
	var got setup.Options
	var out, errOut bytes.Buffer
	code := runCLI(context.Background(), []string{
		"--repo", "example-org/app", "--parallel", "4", "--labels=", "--dry-run",
		"--root", "/srv/ghaset", "--runner-version", "2.338.2", "--name-prefix", "builder",
	}, &out, &errOut, commands{setup: func(_ context.Context, opts setup.Options, _, _ io.Writer) error {
		got = opts
		return nil
	}})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, &errOut)
	}
	if got.Repo != "example-org/app" || got.Parallel != 4 || !got.DryRun || !got.LabelsSet || got.Labels != "" || got.Root != "/srv/ghaset" || got.RunnerVersion != "2.338.2" || got.NamePrefix != "builder" {
		t.Fatalf("unexpected options: %+v", got)
	}
}

func TestOmittedLabelsCanBeInherited(t *testing.T) {
	code := runCLI(context.Background(), []string{"--org", "example-org", "--parallel", "2"}, io.Discard, io.Discard,
		commands{setup: func(_ context.Context, opts setup.Options, _, _ io.Writer) error {
			if opts.LabelsSet || opts.Yes {
				t.Fatal("omitted flags must not clear saved labels or skip the confirmation")
			}
			return nil
		}})
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
}

func TestInvalidArgumentsDoNotRunSetup(t *testing.T) {
	for _, args := range [][]string{
		{"--unknown"}, {"--parallel", "invalid"}, {"unexpected"}, {"--org", "example-org", "remove"},
		{"remove", "--parallel", "2"}, {"remove", "--keep", "invalid"}, {"remove", "--org", "example-org", "unexpected"},
	} {
		var errOut bytes.Buffer
		code := runCLI(context.Background(), args, io.Discard, &errOut, commands{})
		if code != 2 || errOut.Len() == 0 {
			t.Fatalf("args=%v code=%d stderr=%q", args, code, &errOut)
		}
	}
}

func TestFailureAndCancellationExitCodes(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		if canceled {
			cancel()
		}
		run := commands{
			setup: func(context.Context, setup.Options, io.Writer, io.Writer) error { return errors.New("setup failed") },
			remove: func(context.Context, setup.RemoveOptions, io.Writer, io.Writer) error {
				return errors.New("removal failed")
			},
		}
		want := 1
		if canceled {
			want = 130
		}
		for message, args := range map[string][]string{
			"setup failed":   {"--org", "example-org", "--parallel", "2"},
			"removal failed": {"remove", "--org", "example-org"},
		} {
			var errOut bytes.Buffer
			code := runCLI(ctx, args, io.Discard, &errOut, run)
			if code != want || !strings.Contains(errOut.String(), message) {
				t.Fatalf("canceled=%v args=%v code=%d stderr=%s", canceled, args, code, &errOut)
			}
		}
		cancel()
	}
}

func TestRemoveCommandForwardsItsOwnSettings(t *testing.T) {
	var got setup.RemoveOptions
	var errOut bytes.Buffer
	code := runCLI(context.Background(), []string{
		"remove", "--repo", "example-org/app", "--keep", "2", "--root", "/srv/ghaset", "--dry-run", "--yes",
	}, io.Discard, &errOut, commands{remove: func(_ context.Context, opts setup.RemoveOptions, _, _ io.Writer) error {
		got = opts
		return nil
	}})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, &errOut)
	}
	want := setup.RemoveOptions{Repo: "example-org/app", Keep: 2, Root: "/srv/ghaset", DryRun: true, Yes: true}
	if got != want {
		t.Fatalf("options = %+v; want %+v", got, want)
	}
}
