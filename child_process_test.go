package ledger

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Go test cache records the files and environment variables a test reads
// itself, not what a child process reads. A test that asks `go` or `git`
// about the repository therefore passes from the cache after the answer has
// changed, unless the inputs also reach the cache key. The helpers here do
// that; TestChildProcessesGoThroughTheHelpers keeps the root package on them.

// GoCommand returns a go command to run at the module root. It first opens
// every directory of the module: an opened directory enters the cache key
// with the name, size and modification time of each entry.
func GoCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command("go", args...)
}

// GitCommand returns a git command. The repository's history is outside the
// module, so the cache key cannot follow it from here: scripts/gate-changed.sh
// passes HEAD, the last release tag and the merge base in this variable, and
// reading it puts them into the key. CI and `make test` use -count=1.
func GitCommand(args ...string) *exec.Cmd {
	_ = os.Getenv("LEDGER_TEST_GIT_STATE")
	return exec.Command("git", args...)
}

func TestChildProcessesGoThroughTheHelpers(t *testing.T) {
	gate, err := os.ReadFile("scripts/gate-changed.sh")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") || path == "child_process_test.go" {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, program := range []string{"go", "git"} {
			for _, call := range []string{`exec.Command("` + program + `"`, `exec.CommandContext(ctx, "` + program + `"`} {
				if strings.Contains(string(src), call) {
					t.Errorf("%s starts %s directly: the test cache does not see what it reads and reuses a stale pass; use GoCommand or GitCommand (child_process_test.go)", path, program)
				}
			}
		}
		// scripts/gate-changed.sh names the tests that depend on git history
		if strings.Contains(string(src), "GitCommand(") {
			named := false
			for _, line := range strings.Split(string(src), "\n") {
				if name, ok := strings.CutPrefix(line, "func Test"); ok {
					name, _, _ = strings.Cut(name, "(")
					named = named || strings.Contains(string(gate), "Test"+name)
				}
			}
			if !named {
				t.Errorf("%s uses GitCommand, but scripts/gate-changed.sh runs none of its tests with LEDGER_TEST_GIT_STATE", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
