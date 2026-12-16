package cli

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const agentUnit = "frpdash-agent"

// agentService starts and stops the agent on this machine.
type agentService interface {
	Running(ctx context.Context) bool
	// SetRunning starts or stops the agent, now and at every boot.
	SetRunning(ctx context.Context, on bool) error
}

// systemdAgent is the installed frpdash-agent service.
type systemdAgent struct{}

func (systemdAgent) Running(ctx context.Context) bool {
	return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", agentUnit).Run() == nil
}

func (systemdAgent) SetRunning(ctx context.Context, on bool) error {
	verb := "disable"
	if on {
		verb = "enable"
	}
	out, err := exec.CommandContext(ctx, "systemctl", verb, "--now", agentUnit).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("systemctl %s --now %s: %w: %s", verb, agentUnit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// tunnelSSHPort returns the port of the SSH server this command was reached
// through when that SSH connection came over a tunnel (from this machine's own
// loopback address), and 0 otherwise. sudo drops SSH_CONNECTION, so the
// parent processes are searched too.
func tunnelSSHPort(getenv func(string) string) int {
	if port, ok := parseSSHConnection(getenv("SSH_CONNECTION")); ok {
		return port
	}
	for pid := os.Getppid(); pid > 1; pid = parentPID(pid) {
		env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
		if err != nil {
			continue
		}
		for kv := range strings.SplitSeq(string(env), "\x00") {
			if v, found := strings.CutPrefix(kv, "SSH_CONNECTION="); found {
				port, _ := parseSSHConnection(v)
				return port
			}
		}
	}
	return 0
}

// parseSSHConnection reads "client_ip client_port server_ip server_port". ok
// is false when there is no SSH connection; port is 0 when it is not a tunnel.
func parseSSHConnection(v string) (port int, ok bool) {
	f := strings.Fields(v)
	if len(f) != 4 {
		return 0, false
	}
	if ip := net.ParseIP(f[0]); ip == nil || !ip.IsLoopback() {
		return 0, true
	}
	port, _ = strconv.Atoi(f[3])
	return port, true
}

// parentPID reads the parent from /proc/<pid>/stat; 0 when unknown.
func parentPID(pid int) int {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	// "pid (name) state ppid ...": the name may contain spaces and ")".
	_, rest, _ := strings.Cut(string(b[strings.LastIndexByte(string(b), ')')+1:]), " ")
	f := strings.Fields(rest)
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}
