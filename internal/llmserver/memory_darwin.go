//go:build darwin

package llmserver

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// SystemRAMGB returns total system RAM in GiB on macOS.
func SystemRAMGB() (int, error) {
	out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	bytes, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse hw.memsize: %w", err)
	}
	return int(bytes / (1024 * 1024 * 1024)), nil
}
