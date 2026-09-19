package main

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// minBDDVersion is the lowest bdd version orcha supports. orcha pins the bdd
// Go library and shells out to the bdd CLI; the two must be on the same
// release so the SQLite schema and command surface agree.
const minBDDVersion = "1.1.1"

// checkBDDVersion shells out to `bdd version` and verifies the installed bdd
// is at least minBDDVersion.
func checkBDDVersion(projectDir string) Result {
	path, err := exec.LookPath("bdd")
	if err != nil {
		return Result{Level: levelFail, Message: "bdd was not found on PATH"}
	}

	out, err := exec.Command(path, "version").CombinedOutput() //nolint:gosec
	raw := strings.TrimSpace(strings.ReplaceAll(string(out), "\n", " "))
	if err != nil {
		return Result{Level: levelWarn, Message: fmt.Sprintf("could not run 'bdd version': %v (output: %q)", err, raw)}
	}

	detected, ok := parseBDDVersion(raw)
	if !ok {
		return Result{Level: levelWarn, Message: fmt.Sprintf("could not parse 'bdd version' output: %q", raw)}
	}

	if compareBDDVersions(detected, minBDDVersion) < 0 {
		return Result{
			Level: levelWarn,
			Message: fmt.Sprintf(
				"bdd %s is installed but orcha requires >= %s (needed for BDD_WORKSPACE support); upgrade bdd",
				detected, minBDDVersion,
			),
		}
	}

	return Result{Level: levelOK, Message: fmt.Sprintf("bdd %s is installed", detected)}
}

// parseBDDVersion extracts a semver-like "major.minor.patch" string from
// `bdd version` output, e.g. "bdd version 1.1.1 (b8c993d)" -> "1.1.1".
func parseBDDVersion(output string) (string, bool) {
	for _, field := range strings.Fields(output) {
		if v, ok := normalizeBDDVersion(field); ok {
			return v, true
		}
	}
	return "", false
}

// normalizeBDDVersion strips a leading "v" and any trailing suffix (e.g.
// "-dev") from a candidate version token, returning the bare
// "major.minor.patch" string if the token starts with one.
func normalizeBDDVersion(token string) (string, bool) {
	token = strings.TrimPrefix(token, "v")
	parts, ok := splitVersionComponents(token)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d.%d.%d", parts[0], parts[1], parts[2]), true
}

// splitVersionComponents parses the leading "major.minor.patch" numeric
// components of s, tolerating trailing content after the patch number (e.g.
// "1.1.1-dev" or "1.1.1." or "1.1.1(sha)").
func splitVersionComponents(s string) ([3]int, bool) {
	var result [3]int
	segments := strings.SplitN(s, ".", 3)
	if len(segments) != 3 {
		return result, false
	}
	for i, seg := range segments {
		numEnd := 0
		for numEnd < len(seg) && seg[numEnd] >= '0' && seg[numEnd] <= '9' {
			numEnd++
		}
		if numEnd == 0 {
			return result, false
		}
		n, err := strconv.Atoi(seg[:numEnd])
		if err != nil {
			return result, false
		}
		result[i] = n
	}
	return result, true
}

// compareBDDVersions compares two "major.minor.patch" version strings
// numerically, returning -1, 0, or 1 as a < b, a == b, a > b.
func compareBDDVersions(a, b string) int {
	pa, _ := splitVersionComponents(strings.TrimPrefix(a, "v"))
	pb, _ := splitVersionComponents(strings.TrimPrefix(b, "v"))
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
