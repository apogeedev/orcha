//go:build linux

package llmserver

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// SystemRAMGB returns total system RAM in GiB on Linux.
func SystemRAMGB() (int, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			break
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse MemTotal: %w", err)
		}
		return int(kb / (1024 * 1024)), nil
	}
	return 0, fmt.Errorf("MemTotal not found in /proc/meminfo")
}
