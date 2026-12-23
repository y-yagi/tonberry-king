package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryLimitOff(t *testing.T) {
	prefix, err := memoryLimitPrefix("off")
	if prefix != nil || err != nil {
		t.Fatalf("got %v, %v", prefix, err)
	}
}

// A process over the limit is killed while its parent (claude in real use)
// survives, and "$" in an argument is passed through unchanged.
func TestMemoryLimitKillsOnlyTheHog(t *testing.T) {
	// Unique, so that concurrent test runs do not change each other's limit.
	slice := fmt.Sprintf("tonberrytest%d.slice", os.Getpid())
	prefix, err := setupMemorySlice(slice, "100M")
	if err != nil {
		t.Skipf("systemd user manager not available: %v", err)
	}
	t.Cleanup(func() {
		runQuiet("systemctl", "--user", "stop", slice)
		runQuiet("systemctl", "--user", "revert", slice)
	})

	// dd allocates its whole block at once. It has to be the only process
	// allocating: a second one can hit the limit again before the killed
	// process's memory is freed, and then the parent may be picked.
	script := `dd if=/dev/zero of=/dev/null bs=300M count=1 2>/dev/null; echo "alive $? $1"`
	args := append(prefix[1:len(prefix):len(prefix)], "bash", "-c", script, "sh", "$HOME")
	out, err := exec.Command(prefix[0], args...).Output()
	if err != nil {
		t.Fatalf("the parent did not survive: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "alive 137 $HOME" {
		t.Fatalf("got %q", got)
	}
}

func TestMemoryLimitRejectsInvalidValue(t *testing.T) {
	if _, err := setupMemorySlice("tonberrytest.slice", "bogus"); err == nil {
		t.Fatal("an invalid limit was accepted")
	}
}

// launchSession must put the prefix right before the claude command. A fake
// tmux records its arguments, so no real session is started.
func TestLaunchUsesMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	claude := filepath.Join(dir, "claude")
	tmux := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nprintf '%%1\\t/nonexistent\\n'\n"
	for path, body := range map[string]string{filepath.Join(dir, "tmux"): tmux, claude: "#!/bin/sh\n"} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	for name, limit := range map[string][]string{"limited": {"systemd-run", "--scope", "--"}, "off": nil} {
		t.Run(name, func(t *testing.T) {
			c := &controller{store: newStore(filepath.Join(t.TempDir(), "s.json")), claudeBin: claude, limit: limit}
			if _, err := c.launchSession(dir, "cost $HOME", "--model opus"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			want := append([]string{"-y", "50"}, limit...)
			want = append(want, claude, "--model", "opus", "--", "cost $HOME")
			if !strings.HasSuffix(string(got), "\n"+strings.Join(want, "\n")+"\n") {
				t.Fatalf("got:\n%s\nwant suffix %q", got, want)
			}
		})
	}
}
