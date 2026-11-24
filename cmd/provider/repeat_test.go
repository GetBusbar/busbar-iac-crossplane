package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Repeating the registration scenarios must work in the same test process,
// as it does when CI runs tests with -count to expose retained global state.
func TestControllerRegistrationScenariosRepeat(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable,
		"-test.run=^(TestRunSetsUpCRDGateForSafeStart|TestRunWithoutCRDWatchSetsUpControllersBeforeStart)$",
		"-test.count=2")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("controller registration scenarios must pass twice in one process: %v\n%s", err, output)
	}
}
