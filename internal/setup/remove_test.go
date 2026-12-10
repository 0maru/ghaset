package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (m *fakeMachine) removal(keep int) RemoveOptions {
	return RemoveOptions{Org: "example-org", Root: filepath.Join(m.root, "runners"), Keep: keep, Yes: true}
}

func (m *fakeMachine) pool() string {
	return filepath.Join(m.root, "runners", "org", "example-org")
}

// deletions lists the endpoints of the runner deletions sent to GitHub.
func (m *fakeMachine) deletions() []string {
	var endpoints []string
	for _, spec := range m.calls {
		if spec.args[0] == "gh" && optionValue(spec.args, "--method") == "DELETE" {
			endpoints = append(endpoints, spec.args[len(spec.args)-1])
		}
	}
	return endpoints
}

func (m *fakeMachine) runnerDirectories() []string {
	matches, err := filepath.Glob(filepath.Join(m.root, "runners", "*", "*", "runner-*"))
	if err != nil {
		m.t.Fatal(err)
	}
	more, err := filepath.Glob(filepath.Join(m.root, "runners", "*", "*", "*", "runner-*"))
	if err != nil {
		m.t.Fatal(err)
	}
	names := []string{}
	for _, match := range append(matches, more...) {
		names = append(names, filepath.Base(match))
	}
	return names
}

func (m *fakeMachine) serviceFiles() int {
	directory := m.e.systemdUnits
	if m.e.platform == "darwin" {
		directory = filepath.Join(m.e.home, "Library", "LaunchAgents")
	}
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		m.t.Fatal(err)
	}
	return len(entries)
}

func TestRemoveShrinksPoolThenDeletesIt(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(3)); err != nil {
		t.Fatal(err)
	}
	if err := machine.e.remove(context.Background(), machine.removal(1)); err != nil {
		t.Fatal(err)
	}
	// Runner IDs follow registration order, so the two highest slots went first.
	want := []string{"orgs/example-org/actions/runners/3", "orgs/example-org/actions/runners/2"}
	if got := machine.deletions(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("deletions = %v; want %v", got, want)
	}
	if got := machine.runnerDirectories(); len(got) != 1 || got[0] != "runner-01" {
		t.Fatalf("remaining directories = %v", got)
	}
	if len(machine.runners) != 1 || machine.serviceFiles() != 1 || machine.count("uninstall") != 2 {
		t.Fatalf("runners=%d services=%d uninstalls=%d", len(machine.runners), machine.serviceFiles(), machine.count("uninstall"))
	}
	for _, spec := range machine.calls {
		if len(spec.args) > 2 && spec.args[2] == "uninstall" && spec.args[0] != "sudo" {
			t.Fatalf("Linux service uninstall did not use sudo: %v", spec.args)
		}
	}

	// The reduced pool is a normal pool: it can be reused and grown again.
	if err := machine.e.run(context.Background(), machine.options(1)); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 3 {
		t.Fatal("reusing the reduced pool registered a runner")
	}
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 4 || len(machine.runners) != 2 {
		t.Fatal("the reduced pool did not grow by one runner")
	}

	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	if len(machine.runners) != 0 || machine.serviceFiles() != 0 {
		t.Fatalf("runners=%d services=%d after removing the pool", len(machine.runners), machine.serviceFiles())
	}
	if _, err := os.Stat(filepath.Join(machine.root, "runners", "org")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pool directories were left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(machine.root, "runners")); err != nil {
		t.Fatalf("the root itself must stay: %v", err)
	}
	if err := machine.e.remove(context.Background(), machine.removal(0)); err == nil || !strings.Contains(err.Error(), "no runner pool") {
		t.Fatalf("removing a missing pool: %v", err)
	}
}

func TestRemoveLeavesEverythingWhenARunnerIsBusy(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	busy := machine.runners[1]
	busy.Busy = true
	machine.runners[1] = busy
	err := machine.e.remove(context.Background(), machine.removal(0))
	if err == nil || !strings.Contains(err.Error(), "running jobs: "+busy.Name) {
		t.Fatalf("busy runner was not reported: %v", err)
	}
	// The idle runner is processed first, so it must be untouched as well.
	if machine.count("uninstall") != 0 || len(machine.deletions()) != 0 || len(machine.runners) != 2 || len(machine.runnerDirectories()) != 2 {
		t.Fatal("removal started although a runner was busy")
	}
}

func (m *fakeMachine) startJob(id int64) string {
	runner := m.runners[id]
	runner.Busy = true
	m.runners[id] = runner
	return runner.Name
}

func TestRemoveNoticesAJobAcceptedDuringConfirmation(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	removal := machine.removal(0)
	removal.Yes = false
	answer := strings.NewReader("y\n")
	name := ""
	// Both runners are idle when the plan is shown; one picks up a job before the answer.
	machine.e.stdin = readerFunc(func(buffer []byte) (int, error) {
		name = machine.startJob(1)
		return answer.Read(buffer)
	})
	err := machine.e.remove(context.Background(), removal)
	if err == nil || !strings.Contains(err.Error(), "running jobs: "+name) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("job accepted during confirmation was not reported: %v", err)
	}
	if machine.count("uninstall") != 0 || len(machine.deletions()) != 0 || len(machine.runnerDirectories()) != 2 {
		t.Fatal("removal started although a runner had accepted a job")
	}
}

func TestRemoveNoticesAJobAcceptedWhileOtherRunnersAreRemoved(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(3)); err != nil {
		t.Fatal(err)
	}
	// Runner 2 is the second to go; it picks up a job while runner 3 is uninstalled.
	machine.onUninstall = func() { machine.startJob(2) }
	err := machine.e.remove(context.Background(), machine.removal(0))
	if err == nil || !strings.Contains(err.Error(), "running jobs: "+machine.runners[2].Name) || !strings.Contains(err.Error(), "1 of 3 runners were already removed") {
		t.Fatalf("job accepted during removal was not reported: %v", err)
	}
	if got := machine.runnerDirectories(); machine.count("uninstall") != 1 || len(got) != 2 || len(machine.runners) != 2 || machine.serviceFiles() != 2 {
		t.Fatalf("uninstalls=%d directories=%v runners=%d services=%d", machine.count("uninstall"), got, len(machine.runners), machine.serviceFiles())
	}

	// Once the job is over, the same command removes the rest.
	finished := machine.runners[2]
	finished.Busy = false
	machine.runners[2] = finished
	machine.onUninstall = nil
	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	if len(machine.runners) != 0 || len(machine.runnerDirectories()) != 0 {
		t.Fatal("rerun did not remove the remaining runners")
	}
}

func TestRemoveDryRunAndDeclinedConfirmationChangeNothing(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	machine.e.stdout = &out
	calls := len(machine.calls)
	dryRun := machine.removal(1)
	dryRun.DryRun, dryRun.Yes = true, false
	if err := machine.e.remove(context.Background(), dryRun); err != nil {
		t.Fatal(err)
	}
	if len(machine.calls) != calls {
		t.Fatal("dry run executed a subprocess or called GitHub")
	}
	if !strings.Contains(out.String(), "runner-02") || strings.Contains(out.String(), "runner-01") || !strings.Contains(out.String(), "Runners to keep: 1") {
		t.Fatalf("unexpected plan: %s", &out)
	}

	declined := machine.removal(0)
	declined.Yes = false
	machine.e.stdin = strings.NewReader("n\n")
	if err := machine.e.remove(context.Background(), declined); err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("declined removal: %v", err)
	}
	if machine.count("uninstall") != 0 || len(machine.deletions()) != 0 || len(machine.runners) != 2 || len(machine.runnerDirectories()) != 2 {
		t.Fatal("declined removal changed something")
	}

	machine.e.stdin = strings.NewReader("y\n")
	if err := machine.e.remove(context.Background(), declined); err != nil {
		t.Fatal(err)
	}
	if len(machine.runners) != 0 || len(machine.runnerDirectories()) != 0 {
		t.Fatal("confirmed removal left runners behind")
	}
}

func TestRemoveResumesAfterGitHubRefusesADeletion(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	machine.failDelete = true
	if err := machine.e.remove(context.Background(), machine.removal(0)); err == nil || !strings.Contains(err.Error(), "rerun to continue") {
		t.Fatalf("expected a deletion error: %v", err)
	}
	if len(machine.runners) != 2 || len(machine.runnerDirectories()) != 2 || machine.serviceFiles() != 1 {
		t.Fatalf("failed removal: runners=%d directories=%v services=%d", len(machine.runners), machine.runnerDirectories(), machine.serviceFiles())
	}
	machine.failDelete = false
	// One runner disappears from GitHub by other means before the retry.
	delete(machine.runners, 1)
	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	// Two refused or successful requests for runner 2, none for the missing runner 1.
	if got := machine.deletions(); len(got) != 2 || got[0] != got[1] || !strings.HasSuffix(got[0], "/2") {
		t.Fatalf("deletions = %v", got)
	}
	if len(machine.runners) != 0 || len(machine.runnerDirectories()) != 0 || machine.serviceFiles() != 0 {
		t.Fatal("retry did not finish the removal")
	}
	if _, err := os.Stat(machine.pool()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pool was not deleted: %v", err)
	}
}

func TestRemoveClearsAUnitLeftByAFailedLinuxInstall(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(1)); err != nil {
		t.Fatal(err)
	}
	// The official installer writes .service last, so a failure can leave only the unit.
	if err := os.Remove(filepath.Join(machine.pool(), "runner-01", ".service")); err != nil {
		t.Fatal(err)
	}
	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	if machine.serviceFiles() != 0 || len(machine.runners) != 0 {
		t.Fatalf("services=%d runners=%d", machine.serviceFiles(), len(machine.runners))
	}
}

func TestRemoveOnMacOSUsesTheUserService(t *testing.T) {
	machine := newFakeMachine(t, "darwin")
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	// A registered runner whose service was never installed has no plist to unload.
	if err := os.Remove(filepath.Join(machine.pool(), "runner-02", ".service")); err != nil {
		t.Fatal(err)
	}
	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	if machine.count("sudo") != 0 || machine.count("uninstall") != 1 || len(machine.runners) != 0 {
		t.Fatalf("sudo=%d uninstalls=%d runners=%d", machine.count("sudo"), machine.count("uninstall"), len(machine.runners))
	}
}

func TestRemoveKeepsCredentialsAndRepositoryScope(t *testing.T) {
	t.Setenv("GH_TOKEN", "setup-pat")
	t.Setenv("OP_SERVICE_ACCOUNT_TOKEN", "onepassword-secret")
	machine := newFakeMachine(t, "linux")
	opts := machine.options(1)
	opts.Org, opts.Repo = "", "Example-Org/App"
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	machine.calls = nil
	removal := machine.removal(0)
	removal.Org, removal.Repo = "", "example-org/app"
	if err := machine.e.remove(context.Background(), removal); err != nil {
		t.Fatal(err)
	}
	if got := machine.deletions(); len(got) != 1 || got[0] != "repos/example-org/app/actions/runners/1" {
		t.Fatalf("deletions = %v", got)
	}
	for _, spec := range machine.calls {
		if spec.args[0] == "gh" {
			continue
		}
		for _, entry := range spec.env {
			if strings.HasPrefix(entry, "GH_") || strings.HasPrefix(entry, "OP_") {
				t.Fatalf("%v inherited a credential: %s", spec.args, entry)
			}
		}
	}
	// The owner directory of a repository pool is pruned along with the pool.
	if _, err := os.Stat(filepath.Join(machine.root, "runners", "repo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repository pool directories were left behind: %v", err)
	}
}

func TestRemoveTouchesOnlyWhatThisPoolCreated(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	if err := machine.e.run(context.Background(), machine.options(1)); err != nil {
		t.Fatal(err)
	}
	pool := machine.pool()
	registered := machine.runners[1].Name

	if err := machine.e.remove(context.Background(), RemoveOptions{Org: "example-org", Root: filepath.Join(machine.root, "runners"), Keep: -1, Yes: true}); err == nil {
		t.Fatal("negative --keep was accepted")
	}
	other := machine.removal(0)
	other.Org = "another-org"
	if err := machine.e.remove(context.Background(), other); err == nil || !strings.Contains(err.Error(), "no runner pool") {
		t.Fatalf("pool of another target: %v", err)
	}

	// A directory without the ownership marker stops the removal before it starts.
	foreign := filepath.Join(pool, "runner-03")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := len(machine.calls)
	if err := machine.e.remove(context.Background(), machine.removal(0)); err == nil || !strings.Contains(err.Error(), "not owned by this setup") {
		t.Fatalf("foreign directory: %v", err)
	}
	if len(machine.calls) != calls || len(machine.runners) != 1 {
		t.Fatal("removal started despite a foreign runner directory")
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}

	// An extracted but unregistered slot is deleted locally. A GitHub runner that
	// merely shares its name was registered elsewhere and must stay.
	unregistered := strings.TrimSuffix(registered, "01") + "02"
	if err := extractRunner(filepath.Join(pool, "downloads", "actions-runner-linux-x64-2.338.2.tar.gz"), filepath.Join(pool, "runner-02"),
		instanceMarker{Name: unregistered, URL: "https://github.com/example-org"}); err != nil {
		t.Fatal(err)
	}
	machine.runners[99] = remoteRunner{ID: 99, Name: unregistered, Status: "online"}
	if err := os.WriteFile(filepath.Join(pool, "notes.txt"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	machine.e.stderr = &warnings
	if err := machine.e.remove(context.Background(), machine.removal(0)); err != nil {
		t.Fatal(err)
	}
	if _, ok := machine.runners[99]; !ok || len(machine.runners) != 1 || !strings.Contains(warnings.String(), unregistered) {
		t.Fatalf("runner registered elsewhere: runners=%v warnings=%s", machine.runners, &warnings)
	}
	entries, err := os.ReadDir(pool)
	if err != nil || len(entries) != 1 || entries[0].Name() != "notes.txt" {
		t.Fatalf("pool should retain only the unrelated file: %v %v", entries, err)
	}
}
