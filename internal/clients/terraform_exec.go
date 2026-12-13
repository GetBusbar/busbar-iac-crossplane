package clients

import (
	"context"
	"strings"

	"k8s.io/utils/exec"
)

// TerraformExecutor isolates namespace-owned Terraform processes.
func TerraformExecutor(proxy string) exec.Interface {
	return terraformExecutor{Interface: exec.New(), proxy: proxy}
}

type terraformExecutor struct {
	exec.Interface
	proxy string
}

func (e terraformExecutor) CommandContext(ctx context.Context, name string, args ...string) exec.Cmd {
	return terraformCommand{Cmd: e.Interface.CommandContext(ctx, name, args...), proxy: e.proxy}
}

type terraformCommand struct {
	exec.Cmd
	proxy string
}

func (c terraformCommand) SetEnv(env []string) {
	if c.proxy == "" {
		c.Cmd.SetEnv(env)
		return
	}
	c.Cmd.SetEnv(tenantEnvironment(env, c.proxy))
}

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
