package clients

import (
	"context"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"strings"
	"syscall"
	"time"

	"k8s.io/utils/exec"
)

const terraformWaitDelay = 5 * time.Second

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
	return &processGroupCmd{cmd: cmd, proxy: e.proxy}
}

type processGroupCmd struct {
	cmd   *osexec.Cmd
	proxy string
}

func (c *processGroupCmd) Run() error { return wrapExecErr(c.cmd.Run()) }
func (c *processGroupCmd) CombinedOutput() ([]byte, error) {
	out, err := c.cmd.CombinedOutput()
	return out, wrapExecErr(err)
}
func (c *processGroupCmd) Output() ([]byte, error) {
	out, err := c.cmd.Output()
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
func (c *processGroupCmd) Start() error                       { return wrapExecErr(c.cmd.Start()) }
func (c *processGroupCmd) Wait() error                        { return wrapExecErr(c.cmd.Wait()) }
func (c *processGroupCmd) Stop() {
	if c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
	}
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
