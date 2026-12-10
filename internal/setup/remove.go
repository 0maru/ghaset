package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// RemoveOptions selects the runners to remove from a pool on this machine.
// Keep is the number of lowest-numbered runners to leave in place.
type RemoveOptions struct {
	Org    string
	Repo   string
	Root   string
	Keep   int
	DryRun bool
	Yes    bool
}

// Remove uninstalls the services of runners created by Run, unregisters them
// from GitHub and deletes their directories. Every step can be repeated, so an
// interrupted or failed removal is finished by rerunning the same command.
func Remove(ctx context.Context, opts RemoveOptions, stdout, stderr io.Writer) error {
	e, err := newEngine(stdout, stderr)
	if err != nil {
		return err
	}
	return e.remove(ctx, opts)
}

func (e *engine) remove(ctx context.Context, opts RemoveOptions) error {
	if err := e.checkPlatform(); err != nil {
		return err
	}
	if opts.Keep < 0 || opts.Keep > 999 {
		return errors.New("--keep must be between 0 and 999")
	}
	cfg, err := prepareTarget(Options{Org: opts.Org, Repo: opts.Repo, Root: opts.Root, DryRun: opts.DryRun}, e.home)
	if err != nil {
		return err
	}
	if err := e.checkPoolPath(cfg); err != nil {
		return err
	}
	settings, slots, kept, err := e.removalPlan(cfg, opts.Keep)
	if err != nil {
		return err
	}
	if cfg.DryRun {
		writeRemovalPlan(e.stdout, cfg, slots, kept)
		fmt.Fprintln(e.stdout, "Dry run: no files, services or GitHub registrations changed.")
		return nil
	}
	if err := e.preflight(); err != nil {
		return err
	}
	unlock, err := lockPool(filepath.Join(cfg.pool, "setup.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	// Another completed invocation may have changed the pool before the lock.
	settings, slots, kept, err = e.removalPlan(cfg, opts.Keep)
	if err != nil {
		return err
	}
	writeRemovalPlan(e.stdout, cfg, slots, kept)
	if _, err := e.checkRemovable(ctx, cfg, slots, e.stderr); err != nil {
		return fmt.Errorf("%w; nothing was changed", err)
	}
	if err := e.confirm(ctx, "Remove these runners?", opts.Yes); err != nil {
		return err
	}
	if e.platform == "linux" && len(slots) != 0 {
		if err := e.runCommand(ctx, commandSpec{args: []string{"sudo", "-v"}}); err != nil {
			return err
		}
	}
	// A runner can accept a job while the prompts above wait for an answer, so
	// the first check no longer counts. Refuse the whole removal if one did.
	if _, err := e.checkRemovable(ctx, cfg, slots, io.Discard); err != nil {
		return fmt.Errorf("%w; nothing was changed", err)
	}
	for index, slot := range slots {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Earlier removals take time as well, so look once more right before
		// this runner's service stops. Only the moment in between stays open.
		registered, err := e.checkRemovable(ctx, cfg, slots[index:index+1], io.Discard)
		if err != nil {
			return fmt.Errorf("%w; %d of %d runners were already removed", err, index, len(slots))
		}
		fmt.Fprintf(e.stdout, "Removing %s...\n", slot.name)
		if err := e.uninstallService(ctx, slot.dir); err != nil {
			return err
		}
		if registered[0] {
			if err := e.api(ctx, "DELETE", fmt.Sprintf("%s/%d", cfg.endpoint, slot.id), nil); err != nil {
				return fmt.Errorf("unregister %s (its service is already uninstalled; rerun to continue): %w", slot.name, err)
			}
		}
		if err := removeInstanceDirectory(slot.dir); err != nil {
			return fmt.Errorf("delete %s: %w; %s is no longer registered, so delete the directory manually (files created by jobs can require sudo) and rerun", slot.dir, err, slot.name)
		}
	}
	fmt.Fprintf(e.stdout, "\nRunners removed: %d\n", len(slots))
	if kept != 0 {
		fmt.Fprintf(e.stdout, "Runners remaining: %d\nWorkflow: runs-on: [self-hosted, gha-%s]\n", kept, settings.PoolID)
		return nil
	}
	deleted, err := removePool(cfg)
	if err != nil {
		return err
	}
	if deleted {
		fmt.Fprintf(e.stdout, "Pool deleted: %s\n", cfg.pool)
	} else {
		fmt.Fprintf(e.stdout, "Pool directory kept because it contains files ghaset did not create: %s\n", cfg.pool)
	}
	return nil
}

// removalPlan reads the pool from disk only. It returns the runners numbered
// above keep, highest first, so an interrupted removal leaves a pool that
// setup can still resume with a smaller --parallel.
func (e *engine) removalPlan(cfg configuration, keep int) (poolSettings, []instance, int, error) {
	var settings poolSettings
	manifest := filepath.Join(cfg.pool, "setup.json")
	if err := readJSON(manifest, &settings); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return settings, nil, 0, fmt.Errorf("no runner pool for %s under %s; check the target and --root", cfg.url, cfg.Root)
		}
		return settings, nil, 0, err
	}
	// Runner names derive from these values, and services belong to this machine.
	if settings.Schema != 1 || settings.Target != cfg.url || !prefixPattern.MatchString(settings.Prefix) ||
		settings.PoolID != poolID(cfg.pool, settings.Prefix) || settings.Platform != e.platform || settings.Arch != e.arch {
		return settings, nil, 0, fmt.Errorf("saved settings do not match this pool or machine: %s", manifest)
	}
	entries, err := os.ReadDir(cfg.pool)
	if err != nil {
		return settings, nil, 0, err
	}
	var numbers []int
	kept := 0
	for _, entry := range entries {
		match := slotPattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[1])
		if err != nil || number < 1 || entry.Name() != fmt.Sprintf("runner-%02d", number) {
			return settings, nil, 0, fmt.Errorf("unexpected runner directory name: %s", filepath.Join(cfg.pool, entry.Name()))
		}
		if number <= keep {
			kept++
			continue
		}
		numbers = append(numbers, number)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(numbers)))
	slots := make([]instance, 0, len(numbers))
	for _, number := range numbers {
		slot := slotInstance(cfg, settings, number)
		if _, err := identifyInstance(cfg, &slot); err != nil {
			return settings, nil, 0, err
		}
		slots = append(slots, slot)
	}
	return settings, slots, kept, nil
}

// checkRemovable reports which runners GitHub still has under the ID saved in
// their directory. It fails when one is running a job: stopping its service
// would kill the job, and GitHub refuses to delete it.
func (e *engine) checkRemovable(ctx context.Context, cfg configuration, slots []instance, warnings io.Writer) ([]bool, error) {
	registered := make([]bool, len(slots))
	var busy []string
	for index, slot := range slots {
		// Listing by name, unlike fetching by ID, tells a runner that is already
		// gone apart from a token that cannot see the target at all.
		var result struct {
			Runners []remoteRunner `json:"runners"`
		}
		if err := e.api(ctx, "GET", cfg.endpoint+"?name="+url.QueryEscape(slot.name)+"&per_page=100", &result); err != nil {
			return nil, err
		}
		for _, runner := range result.Runners {
			if slot.id != 0 && runner.ID == slot.id {
				if runner.Name != slot.name {
					return nil, fmt.Errorf("GitHub runner identity differs: %s", slot.name)
				}
				registered[index] = true
				if runner.Busy {
					busy = append(busy, slot.name)
				}
			} else if strings.EqualFold(runner.Name, slot.name) {
				fmt.Fprintf(warnings, "Warning: GitHub has a runner named %s (ID %d) that %s did not register; it stays registered.\n", runner.Name, runner.ID, slot.dir)
			}
		}
	}
	if len(busy) != 0 {
		return nil, fmt.Errorf("runners are running jobs: %s; wait for the jobs to finish or cancel them, then rerun", strings.Join(busy, ", "))
	}
	return registered, nil
}

func (e *engine) uninstallService(ctx context.Context, directory string) error {
	// config.sh writes svc.sh at registration, so without it no service exists.
	if err := regularFile(filepath.Join(directory, "svc.sh")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	serviceFile := filepath.Join(directory, ".service")
	args := []string{"sudo", "./svc.sh", "uninstall"}
	if e.platform != "linux" {
		// The macOS script fails when its plist is absent. The Linux script
		// tolerates that and also clears a unit left by a failed installation.
		installed, err := fileExists(serviceFile)
		if err != nil || !installed {
			return err
		}
		args = args[1:]
	}
	if err := e.runCommand(ctx, commandSpec{args: args, dir: directory}); err != nil {
		return fmt.Errorf("uninstall service in %s: %w", directory, err)
	}
	if exists, err := fileExists(serviceFile); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("service uninstall did not complete in %s", directory)
	}
	return nil
}

// removeInstanceDirectory deletes the ownership marker last, so a directory
// that could only be partly deleted is still recognized on the next run.
func removeInstanceDirectory(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "setup-instance.json" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(directory, entry.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(directory, "setup-instance.json")); err != nil {
		return err
	}
	return os.Remove(directory)
}

// removePool deletes the state ghaset created for an emptied pool, then any
// parent directories below the root that became empty. It reports false when
// the pool directory holds something else and therefore stays.
func removePool(cfg configuration) (bool, error) {
	entries, err := os.ReadDir(cfg.pool)
	if err != nil {
		return false, err
	}
	foreign := false
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == "setup.json" || name == "setup.lock":
		case name == "downloads" || strings.HasPrefix(name, ".ghaset-"):
			if err := os.RemoveAll(filepath.Join(cfg.pool, name)); err != nil {
				return false, err
			}
		default:
			foreign = true
		}
	}
	// The manifest goes after the caches, so a failure above can be retried.
	for _, name := range []string{"setup.json", "setup.lock"} {
		if err := os.Remove(filepath.Join(cfg.pool, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	if foreign {
		return false, nil
	}
	if err := os.Remove(cfg.pool); err != nil {
		return false, err
	}
	for parent := filepath.Dir(cfg.pool); parent != cfg.Root && strings.HasPrefix(parent, cfg.Root+string(filepath.Separator)); parent = filepath.Dir(parent) {
		if os.Remove(parent) != nil {
			break
		}
	}
	return true, nil
}

func writeRemovalPlan(out io.Writer, cfg configuration, slots []instance, kept int) {
	fmt.Fprintf(out, "Target: %s\nPool: %s\nRunners to keep: %d\n", cfg.url, cfg.pool, kept)
	for _, slot := range slots {
		fmt.Fprintf(out, "  remove: %s -> %s\n", slot.name, slot.dir)
	}
}
