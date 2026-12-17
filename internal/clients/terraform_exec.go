package clients

import (
	"context"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/utils/exec"
)

const terraformWaitDelay = 5 * time.Second

// TerraformExit records the process exit outcome of a Terraform CLI invocation.
type TerraformExit struct {
	Started    bool
	Exited     bool
	ExitCode   int
	Signaled   bool
	Signal     syscall.Signal
	ContextErr error
	LaunchErr  error
}

var (
	terraformExitsMu sync.Mutex
	terraformExits   = map[string]TerraformExit{}
)

// TakeTerraformExit returns and removes the last recorded Terraform exit
// outcome for workspace dir.
func TakeTerraformExit(dir string) (TerraformExit, bool) {
	if dir == "" {
		return TerraformExit{}, false
	}
	terraformExitsMu.Lock()
	defer terraformExitsMu.Unlock()
	key := filepath.Clean(dir)
	exit, ok := terraformExits[key]
	if ok {
		delete(terraformExits, key)
	}
	return exit, ok
}

// ClearTerraformExit removes any recorded Terraform exit outcome for workspace dir.
func ClearTerraformExit(dir string) {
	if dir == "" {
		return
	}
	terraformExitsMu.Lock()
	delete(terraformExits, filepath.Clean(dir))
	terraformExitsMu.Unlock()
}

// TerraformExecutor isolates namespace-owned Terraform processes and places every
// Terraform invocation in its own process group so cancellation kills both terraform
// and its go-plugin child (terraform-provider-busbar).
func TerraformExecutor(proxy string) exec.Interface {
	return terraformExecutor{Interface: exec.New(), proxy: proxy}
}

type terraformExecutor struct {
	exec.Interface
	proxy string
}

func configureProcessGroup(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = terraformWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (e terraformExecutor) CommandContext(ctx context.Context, name string, args ...string) exec.Cmd {
	cmd := osexec.CommandContext(ctx, name, args...) //nolint:gosec // implements k8s.io/utils/exec.Interface for Upjet terraform invocations
	configureProcessGroup(cmd)
	var ctxErr func() error
	if ctx != nil {
		ctxErr = ctx.Err
	}
	return &processGroupCmd{cmd: cmd, proxy: e.proxy, ctxErr: ctxErr}
}

type processGroupCmd struct {
	cmd    *osexec.Cmd
	proxy  string
	ctxErr func() error
}

func (c *processGroupCmd) Run() error {
	ClearTerraformExit(c.cmd.Dir)
	err := c.cmd.Run()
	c.recordExit(err)
	return wrapExecErr(err)
}

func (c *processGroupCmd) CombinedOutput() ([]byte, error) {
	ClearTerraformExit(c.cmd.Dir)
	out, err := c.cmd.CombinedOutput()
	c.recordExit(err)
	return out, wrapExecErr(err)
}

func (c *processGroupCmd) Output() ([]byte, error) {
	ClearTerraformExit(c.cmd.Dir)
	out, err := c.cmd.Output()
	c.recordExit(err)
	return out, wrapExecErr(err)
}

func (c *processGroupCmd) SetDir(dir string)       { c.cmd.Dir = dir }
func (c *processGroupCmd) SetStdin(in io.Reader)   { c.cmd.Stdin = in }
func (c *processGroupCmd) SetStdout(out io.Writer) { c.cmd.Stdout = out }
func (c *processGroupCmd) SetStderr(out io.Writer) { c.cmd.Stderr = out }
func (c *processGroupCmd) SetEnv(env []string) {
	if c.proxy == "" {
		c.cmd.Env = env
		return
	}
	c.cmd.Env = tenantEnvironment(env, c.proxy)
}
func (c *processGroupCmd) StdoutPipe() (io.ReadCloser, error) { return c.cmd.StdoutPipe() }
func (c *processGroupCmd) StderrPipe() (io.ReadCloser, error) { return c.cmd.StderrPipe() }
func (c *processGroupCmd) Start() error {
	ClearTerraformExit(c.cmd.Dir)
	err := c.cmd.Start()
	if err != nil {
		c.recordExit(err)
	}
	return wrapExecErr(err)
}
func (c *processGroupCmd) Wait() error {
	err := c.cmd.Wait()
	c.recordExit(err)
	return wrapExecErr(err)
}
func (c *processGroupCmd) Stop() {
	if c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
	}
}

func (c *processGroupCmd) recordExit(err error) {
	if c.cmd.Dir == "" {
		return
	}
	rec := TerraformExit{Started: c.cmd.Process != nil}
	if c.ctxErr != nil {
		rec.ContextErr = c.ctxErr()
	}
	if rec.ContextErr == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		rec.ContextErr = err
	}
	if !rec.Started {
		rec.LaunchErr = err
	} else {
		populateProcessExit(&rec, c.cmd.ProcessState, err)
	}
	terraformExitsMu.Lock()
	terraformExits[filepath.Clean(c.cmd.Dir)] = rec
	terraformExitsMu.Unlock()
}

func populateProcessExit(rec *TerraformExit, ps *os.ProcessState, err error) {
	if ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			applyWaitStatus(rec, ws)
			return
		}
		applyExitCode(rec, ps.ExitCode())
		return
	}
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			applyWaitStatus(rec, ws)
			return
		}
		applyExitCode(rec, exitErr.ExitCode())
		return
	}
	if err == nil {
		rec.Exited = true
	}
}

func applyWaitStatus(rec *TerraformExit, ws syscall.WaitStatus) {
	if ws.Signaled() {
		rec.Signaled = true
		rec.Signal = ws.Signal()
		rec.ExitCode = -1
		return
	}
	rec.Exited = ws.Exited()
	rec.ExitCode = ws.ExitStatus()
}

func applyExitCode(rec *TerraformExit, code int) {
	rec.ExitCode = code
	rec.Exited = code >= 0
	rec.Signaled = code < 0
}

func wrapExecErr(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		return exec.CodeExitError{Err: exitErr, Code: exitErr.ExitCode()}
	}
	return err
}

// tenantEnvironment routes tenant Terraform through the egress proxy. Go never
// proxies loopback targets, whatever NO_PROXY says, so this also relies on the
// pinned terraform-provider-busbar refusing HTTP redirects (see
// TERRAFORM_PROVIDER_REF in the Makefile) and on tenant endpoints being public.
func tenantEnvironment(env []string, proxy string) []string {
	filtered := make([]string, 0, len(env)+6)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "BUSBAR_ENDPOINT", "BUSBAR_ADMIN_TOKEN", "BUSBAR_CLIENT_CERT_PEM", "BUSBAR_CLIENT_KEY_PEM",
			"BUSBAR_CA_CERT_PEM", "BUSBAR_INSECURE", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY",
			"TF_REATTACH_PROVIDERS":
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy, "NO_PROXY=",
		"https_proxy="+proxy, "http_proxy="+proxy, "no_proxy=")
}

// RunTerraformInit preserves launch errors that k8s.io/utils/exec reduces to
// ErrExecutableNotFound and isolates Terraform in its own process group.
func RunTerraformInit(ctx context.Context, dir, proxy string, upgrade bool) ([]byte, error) {
	var cmd *osexec.Cmd
	if upgrade {
		cmd = osexec.CommandContext(ctx, "terraform", "init", "-input=false", "-upgrade") //nolint:gosec // fixed terraform binary and literal arguments
	} else {
		cmd = osexec.CommandContext(ctx, "terraform", "init", "-input=false") //nolint:gosec // fixed terraform binary and literal arguments
	}
	configureProcessGroup(cmd)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if proxy != "" {
		cmd.Env = tenantEnvironment(cmd.Env, proxy)
	}
	return cmd.CombinedOutput()
}
