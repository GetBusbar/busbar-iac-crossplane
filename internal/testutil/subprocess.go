// Package testutil provides helpers shared by provider tests.
package testutil

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// RunInSubprocess runs the named test in a fresh process of this same test binary, located by os.Executable.
// Callers must return when it returns false; true means the caller is running in the
// child process.
func RunInSubprocess(t *testing.T) bool {
	t.Helper()
	const sentinel = "PROVIDER_BUSBAR_TEST_SUBPROCESS"
	if os.Getenv(sentinel) == t.Name() {
		return true
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, sentinel+"=") {
			env = append(env, entry)
		}
	}
	// Execute only the running test image, never a command name or caller-supplied argv[0].
	// The arguments select one escaped test name; no shell interprets them.
	var output bytes.Buffer
	cmd := &exec.Cmd{
		Path:   executable,
		Args:   []string{executable, "-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1"},
		Env:    append(env, sentinel+"="+t.Name()),
		Stdout: &output,
		Stderr: &output,
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("isolated test %s failed to start: %v", t.Name(), err)
	}
	timer := time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("isolated test %s failed: %v\n%s", t.Name(), err, output.String())
	}
	return false
}
