package setup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type archiveFixtureEntry struct {
	name   string
	data   string
	target string
	kind   byte
	mode   int64
}

func makeArchiveFixture(t *testing.T, directory string, entries []archiveFixtureEntry) string {
	t.Helper()
	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, entry := range entries {
		kind := entry.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		mode := entry.mode
		if mode == 0 {
			mode = 0o644
		}
		header := &tar.Header{Name: entry.name, Mode: mode, Typeflag: kind, Linkname: entry.target}
		if kind == tar.TypeReg {
			header.Size = int64(len(entry.data))
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := tarWriter.Write([]byte(entry.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(directory, "runner.tar.gz")
	if err := os.WriteFile(archive, compressed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return archive
}

func TestExtractRunnerPreservesExecutableAndInternalLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runner extraction supports Unix service platforms")
	}
	directory := t.TempDir()
	archive := makeArchiveFixture(t, directory, []archiveFixtureEntry{
		{name: "./", kind: tar.TypeDir, mode: 0o755},
		{name: "./config.sh", data: "#!/bin/sh\nexit 0\n", mode: 0o4755},
		{name: "bin/worker", data: "worker contents", mode: 0o755},
		{name: "bin/alias", kind: tar.TypeSymlink, target: "worker"},
		{name: "bin/copy", kind: tar.TypeLink, target: "bin/worker"},
	})
	destination := filepath.Join(directory, "runner-01")
	marker := instanceMarker{Name: "host-pool-01", URL: "https://github.com/example"}
	if err := extractRunner(archive, destination, marker); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(destination, "config.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 || info.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("unexpected executable permissions: %v", info.Mode())
	}
	for _, filename := range []string{"bin/worker", "bin/alias", "bin/copy"} {
		data, err := os.ReadFile(filepath.Join(destination, filename))
		if err != nil || string(data) != "worker contents" {
			t.Fatalf("read %s: %q, %v", filename, data, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(destination, "setup-instance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var actual instanceMarker
	if err := json.Unmarshal(data, &actual); err != nil || actual != marker {
		t.Fatalf("marker: %+v, %v", actual, err)
	}
	info, err = os.Stat(destination)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("private runner directory: %v, %v", info, err)
	}
}

func TestExtractRunnerRejectsUnsafeEntries(t *testing.T) {
	cases := map[string][]archiveFixtureEntry{
		"parent traversal":  {{name: "../outside", data: "replacement"}},
		"absolute path":     {{name: "/absolute", data: "replacement"}},
		"backslash path":    {{name: "..\\outside", data: "replacement"}},
		"escaping symlink":  {{name: "bin/alias", kind: tar.TypeSymlink, target: "../../outside"}},
		"escaping hardlink": {{name: "copy", kind: tar.TypeLink, target: "../outside"}},
		"duplicate file":    {{name: "config.sh", data: "one"}, {name: "config.sh", data: "two"}},
		"reserved marker":   {{name: "setup-instance.json", data: "{}"}},
		"device file":       {{name: "device", kind: tar.TypeFifo}},
		"symlink parent": {
			{name: "alias", kind: tar.TypeSymlink, target: "."},
			{name: "alias/nested", kind: tar.TypeSymlink, target: "../config.sh"},
			{name: "config.sh", data: "script"},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			outside := filepath.Join(directory, "outside")
			if err := os.WriteFile(outside, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			archive := makeArchiveFixture(t, directory, entries)
			destination := filepath.Join(directory, "runner-01")
			if err := extractRunner(archive, destination, instanceMarker{}); err == nil {
				t.Fatal("expected unsafe archive to fail")
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatalf("runner was published: %v", err)
			}
			data, err := os.ReadFile(outside)
			if err != nil || string(data) != "untouched" {
				t.Fatalf("outside file changed: %q, %v", data, err)
			}
		})
	}
}

func TestExtractRunnerRejectsSymlinkTraversalAfterResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions differ on Windows")
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "outside"), []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := makeArchiveFixture(t, directory, []archiveFixtureEntry{
		{name: "d/a", kind: tar.TypeSymlink, target: ".."},
		// Lexically this is d/outside. Resolving d/a first escapes staging.
		{name: "bad", kind: tar.TypeSymlink, target: "d/a/../outside"},
	})
	destination := filepath.Join(directory, "runner-01")
	if err := extractRunner(archive, destination, instanceMarker{}); err == nil {
		t.Fatal("expected resolved symlink escape to fail")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("runner was published: %v", err)
	}
}

func TestExtractRunnerRejectsTruncatedGzipBeforePublication(t *testing.T) {
	directory := t.TempDir()
	archive := makeArchiveFixture(t, directory, []archiveFixtureEntry{{name: "config.sh", data: "script"}})
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, data[:len(data)-4], 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(directory, "runner-01")
	if err := extractRunner(archive, destination, instanceMarker{}); err == nil {
		t.Fatal("expected truncated gzip footer to fail")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("runner was published: %v", err)
	}
	staging, err := filepath.Glob(filepath.Join(directory, ".ghaset-extract-*"))
	if err != nil || len(staging) != 0 {
		t.Fatalf("temporary extraction directories remain: %v, %v", staging, err)
	}
}

func TestExtractRunnerKeepsExistingDestination(t *testing.T) {
	directory := t.TempDir()
	archive := makeArchiveFixture(t, directory, []archiveFixtureEntry{{name: "config.sh", data: "new"}})
	destination := filepath.Join(directory, "runner-01")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(destination, "keep")
	if err := os.WriteFile(sentinel, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractRunner(archive, destination, instanceMarker{}); err == nil {
		t.Fatal("expected existing destination to fail")
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "existing" {
		t.Fatalf("existing runner changed: %q, %v", data, err)
	}
}
