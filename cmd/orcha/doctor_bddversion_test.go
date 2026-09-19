package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// installFakeBDD writes a fake `bdd` executable onto a fresh PATH that
// prints output to stdout, and returns the projectDir arg unused by these
// tests (checkBDDVersion only depends on PATH).
func installFakeBDD(t *testing.T, output string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake bdd script requires a POSIX shell")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "bdd")
	body := "#!/bin/sh\ncat <<'EOF'\n" + output + "\nEOF\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestParseBDDVersion(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   string
		ok     bool
	}{
		{"real world", "bdd version 1.1.1 (b8c993d)", "1.1.1", true},
		{"leading v", "bdd version v1.1.1 (b8c993d)", "1.1.1", true},
		{"trailing suffix", "bdd version 1.1.1-dev (b8c993d)", "1.1.1", true},
		{"bare version", "1.1.1", "1.1.1", true},
		{"unparseable", "command not found", "", false},
		{"empty", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseBDDVersion(c.output)
			if ok != c.ok {
				t.Fatalf("parseBDDVersion(%q) ok = %v, want %v", c.output, ok, c.ok)
			}
			if ok && got != c.want {
				t.Fatalf("parseBDDVersion(%q) = %q, want %q", c.output, got, c.want)
			}
		})
	}
}

func TestCompareBDDVersions(t *testing.T) {
	cases := []struct {
		version string
		want    int // sign relative to minBDDVersion (1.1.1)
	}{
		{"1.1.1", 0},
		{"1.1.2", 1},
		{"1.2.0", 1},
		{"2.0.0", 1},
		{"1.1.0", -1},
		{"1.0.9", -1},
		{"1.1.10", 1}, // numeric compare, not lexical ("1.1.10" < "1.1.1" as strings)
	}
	for _, c := range cases {
		t.Run(c.version, func(t *testing.T) {
			got := compareBDDVersions(c.version, minBDDVersion)
			sign := 0
			switch {
			case got < 0:
				sign = -1
			case got > 0:
				sign = 1
			}
			if sign != c.want {
				t.Fatalf("compareBDDVersions(%q, %q) = %d, want sign %d", c.version, minBDDVersion, got, c.want)
			}
		})
	}
}

func TestCheckBDDVersionNotFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	result := checkBDDVersion(t.TempDir())
	if result.Level != levelFail || !strings.Contains(result.Message, "not found") {
		t.Fatalf("result = %+v, want FAIL mentioning not found", result)
	}
}

func TestCheckBDDVersionOK(t *testing.T) {
	installFakeBDD(t, "bdd version 1.1.1 (b8c993d)")
	result := checkBDDVersion(t.TempDir())
	if result.Level != levelOK || !strings.Contains(result.Message, "1.1.1") {
		t.Fatalf("result = %+v, want OK mentioning 1.1.1", result)
	}
}

func TestCheckBDDVersionNewer(t *testing.T) {
	installFakeBDD(t, "bdd version 1.2.0 (abc1234)")
	result := checkBDDVersion(t.TempDir())
	if result.Level != levelOK || !strings.Contains(result.Message, "1.2.0") {
		t.Fatalf("result = %+v, want OK mentioning 1.2.0", result)
	}
}

func TestCheckBDDVersionTooOld(t *testing.T) {
	installFakeBDD(t, "bdd version 1.1.0 (deadbee)")
	result := checkBDDVersion(t.TempDir())
	if result.Level != levelWarn {
		t.Fatalf("result = %+v, want WARN", result)
	}
	if !strings.Contains(result.Message, "1.1.0") || !strings.Contains(result.Message, minBDDVersion) {
		t.Fatalf("result = %+v, want message with detected and minimum versions", result)
	}
}

func TestCheckBDDVersionUnparseable(t *testing.T) {
	installFakeBDD(t, "not a version string")
	result := checkBDDVersion(t.TempDir())
	if result.Level != levelWarn || !strings.Contains(result.Message, "not a version string") {
		t.Fatalf("result = %+v, want WARN including raw output", result)
	}
}
