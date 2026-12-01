// Package testutil provides helpers shared by provider tests.
package testutil

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// RunInSubprocess runs the named test in a fresh process of this same test binary (os.Args[0], which go test
// starts by its absolute path). Callers must return when it returns false; true means the caller is running in the
// child process.
func RunInSubprocess(t *testing.T) bool {
	t.Helper()
	const sentinel = "PROVIDER_BUSBAR_TEST_SUBPROCESS"
	if os.Getenv(sentinel) == t.Name() {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1") //nolint:gosec // re-executes this same test binary with a quoted test name
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, sentinel+"=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, sentinel+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated test %s failed: %v\n%s", t.Name(), err, output)
	}
	return false
}
