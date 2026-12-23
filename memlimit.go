package main

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

const (
	// memorySlice holds every session launched from the dashboard, so the limit
	// covers their total: a limit per session would not protect the machine when
	// several of them are busy at once.
	memorySlice      = "tonberry.slice"
	defaultMemoryMax = "60%"
)

// setupMemoryLimit limits the total memory of launched sessions to max (a
// systemd MemoryMax value such as 16G or 60%) and returns the command prefix
// that puts a session under the limit. The prefix is nil when max is "off".
func setupMemoryLimit(max string) ([]string, error) {
	if max == "off" {
		return nil, nil
	}
	return setupMemorySlice(memorySlice, max)
}

func setupMemorySlice(slice, max string) ([]string, error) {
	// Without the swap limit a runaway process would fill the swap first and
	// make the whole desktop unresponsive.
	if err := runQuiet("systemctl", "--user", "set-property", "--runtime", slice,
		"MemoryMax="+max, "MemorySwapMax=0"); err != nil {
		return nil, err
	}
	prefix := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect", "--slice=" + slice,
		// The default description is the command line, which would put the prompt in the journal.
		"--description=tonberry-king session",
		// The prompt may contain "$".
		"--expand-environment=no",
		// Only the process using the most memory is killed. The default (stop)
		// would take claude down with it.
		"--property=OOMPolicy=continue", "--"}
	// Try it once so an unsupported option shows up here, not as a failing launch.
	if err := runQuiet(append(prefix[:len(prefix):len(prefix)], "true")...); err != nil {
		return nil, err
	}
	return prefix, nil
}

// memoryLimitPrefix is setupMemoryLimit for serve. A limit the user asked for
// must work; the default one is skipped with a warning where systemd is missing.
func memoryLimitPrefix(max string) ([]string, error) {
	explicit := max != ""
	if !explicit {
		max = defaultMemoryMax
	}
	prefix, err := setupMemoryLimit(max)
	switch {
	case err != nil && explicit:
		return nil, fmt.Errorf("memory limit %q: %w", max, err)
	case err != nil:
		log.Printf("launched sessions have no memory limit: %v", err)
	case prefix != nil:
		log.Printf("launched sessions may use %s of memory in total (%s)", max, memorySlice)
	}
	return prefix, nil
}

func runQuiet(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}
