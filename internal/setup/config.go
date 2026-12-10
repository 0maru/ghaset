package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Options describes a persistent pool of runners on the current machine.
// LabelsSet distinguishes an omitted --labels flag from --labels="".
type Options struct {
	Org           string
	Repo          string
	Parallel      int
	Labels        string
	LabelsSet     bool
	RunnerGroup   string
	NamePrefix    string
	Root          string
	RunnerVersion string
	InstallDeps   bool
	DryRun        bool
	Yes           bool
}

type configuration struct {
	Options
	target   string
	url      string
	endpoint string
	pool     string
}

type poolSettings struct {
	Schema   int      `json:"schema"`
	Target   string   `json:"target"`
	Prefix   string   `json:"prefix"`
	Labels   []string `json:"labels"`
	Group    string   `json:"group"`
	PoolID   string   `json:"pool_id"`
	Platform string   `json:"platform"`
	Arch     string   `json:"arch"`
}

type instanceMarker struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type runnerConfig struct {
	ID   int64  `json:"agentId"`
	Name string `json:"agentName"`
	URL  string `json:"gitHubUrl"`
}

type instance struct {
	name string
	dir  string
	id   int64
}

var (
	ownerPattern   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	repoPattern    = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	prefixPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$`)
	labelPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+$`)
	pathPattern    = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	slotPattern    = regexp.MustCompile(`^runner-([0-9]+)$`)
)

var errTargetChoice = errors.New("specify exactly one of --org ORG or --repo OWNER/REPO")

func prepareOptions(opts Options, home string) (configuration, error) {
	if (opts.Org == "") == (opts.Repo == "") {
		return configuration{Options: opts}, errTargetChoice
	}
	if opts.Parallel < 1 || opts.Parallel > 999 {
		return configuration{Options: opts}, errors.New("--parallel must be between 1 and 999")
	}
	return prepareTarget(opts, home)
}

// prepareTarget resolves the target and pool location without requiring a
// capacity, so removal can locate a pool by --org/--repo and --root alone.
func prepareTarget(opts Options, home string) (configuration, error) {
	cfg := configuration{Options: opts}
	if (opts.Org == "") == (opts.Repo == "") {
		return cfg, errTargetChoice
	}
	kind, endpoint, target := "org", "orgs/", opts.Org
	if opts.Org != "" {
		if !ownerPattern.MatchString(opts.Org) {
			return cfg, errors.New("--org must be an organization login, not a URL")
		}
	} else {
		parts := strings.Split(opts.Repo, "/")
		if len(parts) != 2 || !ownerPattern.MatchString(parts[0]) || !repoPattern.MatchString(parts[1]) || parts[1] == "." || parts[1] == ".." {
			return cfg, errors.New("--repo must use OWNER/REPO format, not a URL")
		}
		if opts.RunnerGroup != "" {
			return cfg, errors.New("--runner-group is available only with --org")
		}
		kind, endpoint, target = "repo", "repos/", opts.Repo
	}
	if opts.RunnerGroup != "" && (strings.TrimSpace(opts.RunnerGroup) == "" || strings.ContainsAny(opts.RunnerGroup, "\r\n\x00")) {
		return cfg, errors.New("--runner-group must be a non-empty single line")
	}
	if opts.NamePrefix != "" && !prefixPattern.MatchString(opts.NamePrefix) {
		return cfg, errors.New("--name-prefix must be 1-40 letters, digits, underscores or hyphens, starting with a letter or digit")
	}
	if opts.RunnerVersion != "" && !versionPattern.MatchString(opts.RunnerVersion) {
		return cfg, errors.New("--runner-version must look like 2.338.2 or v2.338.2")
	}
	root := opts.Root
	if root == "" {
		root = filepath.Join(home, "ghaset-runners")
	} else if root == "~" {
		root = home
	} else if strings.HasPrefix(root, "~/") {
		root = filepath.Join(home, root[2:])
	}
	root, err := canonicalPath(root)
	if err != nil {
		return cfg, fmt.Errorf("resolve --root: %w", err)
	}
	if !pathPattern.MatchString(root) {
		return cfg, errors.New("--root must not contain spaces or special characters (official service template limitation)")
	}
	cfg.Root = root
	cfg.target = strings.ToLower(target)
	cfg.url = "https://github.com/" + cfg.target
	cfg.endpoint = endpoint + cfg.target + "/actions/runners"
	cfg.pool = filepath.Join(root, kind, filepath.FromSlash(cfg.target))
	if opts.Root == "" {
		if err := checkLegacyDefault(cfg, home, kind); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// A renamed default must not silently add a second pool beside an existing one.
// Keep the old directory in place because installed services reference it.
func checkLegacyDefault(cfg configuration, home, kind string) error {
	legacyRoot, err := canonicalPath(filepath.Join(home, "ghset-runners"))
	if err != nil {
		return fmt.Errorf("inspect legacy runner root: %w", err)
	}
	legacyPool := filepath.Join(legacyRoot, kind, filepath.FromSlash(cfg.target))
	if legacyPool == cfg.pool {
		return nil
	}
	legacyExists, err := fileExists(filepath.Join(legacyPool, "setup.json"))
	if err != nil {
		return fmt.Errorf("inspect legacy runner state: %w", err)
	}
	if !legacyExists {
		return nil
	}
	currentExists, err := fileExists(filepath.Join(cfg.pool, "setup.json"))
	if err != nil {
		return fmt.Errorf("inspect runner state: %w", err)
	}
	if currentExists {
		return fmt.Errorf("runner state exists in both %s and %s; specify --root explicitly to choose a pool", legacyPool, cfg.pool)
	}
	return fmt.Errorf("existing runner state found at %s; rerun with --root %q to reuse it after the ghset-to-ghaset rename", legacyPool, legacyRoot)
}

// Resolve existing ancestors too, so two aliases for the same root share a lock.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return "", err
	}
	resolved, err = canonicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(abs)), nil
}

func (e *engine) settings(cfg configuration) (poolSettings, error) {
	var existing poolSettings
	manifest := filepath.Join(cfg.pool, "setup.json")
	err := readJSON(manifest, &existing)
	hasExisting := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return existing, err
	}
	prefix := cfg.NamePrefix
	if prefix == "" {
		prefix = existing.Prefix
	}
	if prefix == "" {
		prefix = strings.Split(e.hostname, ".")[0]
		prefix = regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(prefix, "-")
		prefix = strings.Trim(prefix, "-_")
		if len(prefix) > 30 {
			prefix = prefix[:30]
		}
		if prefix == "" {
			prefix = "runner"
		}
	}
	if !prefixPattern.MatchString(prefix) {
		return existing, fmt.Errorf("invalid runner prefix in %s", manifest)
	}
	labels := append([]string{}, existing.Labels...)
	if cfg.LabelsSet {
		labels = []string{}
		seen := make(map[string]bool)
		for _, label := range strings.Split(cfg.Labels, ",") {
			label = strings.ToLower(strings.TrimSpace(label))
			if label == "" {
				continue
			}
			if !labelPattern.MatchString(label) {
				return existing, errors.New("labels must be 1-64 letters, digits, periods, underscores or hyphens")
			}
			if !seen[label] {
				labels = append(labels, label)
				seen[label] = true
			}
		}
		sort.Strings(labels)
	}
	group := cfg.RunnerGroup
	if group == "" {
		group = existing.Group
	}
	settings := poolSettings{
		Schema: 1, Target: cfg.url, Prefix: prefix, Labels: labels,
		Group: group, PoolID: poolID(cfg.pool, prefix),
		Platform: e.platform, Arch: e.arch,
	}
	if hasExisting && !reflect.DeepEqual(existing, settings) {
		return settings, fmt.Errorf("existing settings differ: %s; reuse the original settings or choose another --root", manifest)
	}
	entries, err := os.ReadDir(cfg.pool)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return settings, err
	}
	for _, entry := range entries {
		match := slotPattern.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[1])
		if err != nil || number > cfg.Parallel {
			return settings, fmt.Errorf("reducing capacity is not automatic: %s already exists; run ghaset remove with --keep %d first", filepath.Join(cfg.pool, entry.Name()), cfg.Parallel)
		}
	}
	return settings, nil
}

func poolID(pool, prefix string) string {
	digest := sha256.Sum256([]byte(pool + "|" + prefix))
	return hex.EncodeToString(digest[:])[:10]
}

func instances(cfg configuration, settings poolSettings) []instance {
	result := make([]instance, 0, cfg.Parallel)
	for index := 1; index <= cfg.Parallel; index++ {
		result = append(result, slotInstance(cfg, settings, index))
	}
	return result
}

func slotInstance(cfg configuration, settings poolSettings, index int) instance {
	return instance{
		name: fmt.Sprintf("%s-%s-%02d", settings.Prefix, settings.PoolID, index),
		dir:  filepath.Join(cfg.pool, fmt.Sprintf("runner-%02d", index)),
	}
}

func readJSON(path string, target any) error {
	if err := regularFile(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// The Actions runner can write its .runner JSON with a UTF-8 BOM.
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("invalid configuration in %s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, value any) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".ghaset-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func regularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file: %s", path)
	}
	return nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func writePlan(out io.Writer, cfg configuration, settings poolSettings, slots []instance) {
	fmt.Fprintf(out, "Target: %s\nPlatform: %s-%s\nPool: %s\nParallel jobs: %d\n", cfg.url, settings.Platform, settings.Arch, cfg.pool, cfg.Parallel)
	for _, slot := range slots {
		state := "register"
		if slot.id != 0 {
			state = "reuse"
		}
		fmt.Fprintf(out, "  %s: %s -> %s\n", state, slot.name, slot.dir)
	}
}
