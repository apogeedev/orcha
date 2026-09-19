package llmserver

import (
	"os/exec"
	"strconv"
	"strings"
)

// ServerInfo describes a running llama-server process.
type ServerInfo struct {
	PID     int
	Command string
}

// OtherLlamaServers returns running llama-server processes whose --port differs
// from configPort. selfPID is excluded. Best-effort: errors are silently
// ignored by callers.
func OtherLlamaServers(selfPID, configPort int) ([]ServerInfo, error) {
	out, err := exec.Command("ps", "-eo", "pid,command").Output()
	if err != nil {
		return nil, err
	}

	var results []ServerInfo
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "llama-server") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == selfPID {
			continue
		}
		port := extractPort(fields[1:])
		if port != 0 && port == configPort {
			continue
		}
		results = append(results, ServerInfo{PID: pid, Command: strings.Join(fields[1:], " ")})
	}
	return results, nil
}

func extractPort(args []string) int {
	for i, arg := range args {
		if arg == "--port" && i+1 < len(args) {
			p, _ := strconv.Atoi(args[i+1])
			return p
		}
	}
	return 0
}

// processCmdLine returns the command line of the process with the given PID.
// Uses ps for cross-platform compatibility (macOS + Linux).
func processCmdLine(pid int) (string, error) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
