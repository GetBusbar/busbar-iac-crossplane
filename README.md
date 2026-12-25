# busbar-iac-crossplane

A [Crossplane](https://www.crossplane.io) provider that manages Busbar 1.6.0 governance objects as Kubernetes custom resources through the Busbar admin API. It is a standalone Crossplane provider package. It is not linked into the default Busbar 1.6.0 distribution and runs in your Crossplane control plane, not inside the gateway.

| | |
|---|---|
| **Kind** | Crossplane provider (Upjet v2, Terraform CLI runtime) |
| **Package** | `ghcr.io/getbusbar/provider-busbar` |
| **Go module** | `github.com/GetBusbar/busbar-iac-crossplane` |
| **Busbar** | 1.6.0 |
| **License** | Apache-2.0 |

[Busbar](https://github.com/GetBusbar/busbar) · [Plugin Guide](https://github.com/GetBusbar/busbar/blob/main/docs/plugins.md) · [Terraform provider](https://github.com/GetBusbar/terraform-provider-busbar) · [Security](SECURITY.md)

## Overview

The provider is generated with [Upjet](https://github.com/crossplane/upjet) from [`terraform-provider-busbar`](https://github.com/GetBusbar/terraform-provider-busbar), which is built on `terraform-plugin-framework` and uses protocol 6. The upstream Terraform provider serves as its runtime engine.

### Managed resources

| Kind         | API group                     | Terraform resource   | Purpose |
|--------------|-------------------------------|----------------------|---------|
| `VirtualKey` | `busbar.busbar.crossplane.io` | `busbar_virtual_key` | A pool-scoped governance key. Busbar returns its bearer token once, as a connection secret. |
| `Hook`       | `busbar.busbar.crossplane.io` | `busbar_hook`        | A routing hook backed by a signed hook plugin installed on the gateway (`module`). Busbar 1.6.0 does not support the legacy `webhook` and `socket` fields. |
| `Config`     | `busbar.busbar.crossplane.io` | `busbar_config`      | The gateway's full configuration document, applied as a whole. It is a per-gateway singleton: manage at most one. Deleting it leaves the applied configuration in place. |

- **Dual scope:** both the cluster-scoped (`busbar.busbar.crossplane.io`) and namespaced (`busbar.busbar.m.crossplane.io`) API groups are generated, following the Upjet v2 dual-scope provider layout.
- **No data sources:** the read-only `busbar_info` Terraform data source is intentionally not exposed. Crossplane models managed (writable) resources, not data sources.

### Provider engine: Terraform CLI runtime

Upjet's native Go-schema bridge for framework resources needs to import the provider's `fwprovider.Provider` object at code-generation time. Busbar's provider factory lives in an `internal/` package, so third parties cannot import it. This provider therefore uses Upjet's **CLI / native-runner runtime path**:

1. Resources are generated from the provider's published schema (`config/schema.json`, produced by `terraform providers schema -json`).
2. They are reconciled by driving the actual `terraform-provider-busbar` binary at runtime.

This path works whether the upstream provider uses SDKv2 or the plugin framework. See `config/provider.go` for the wiring and `config/schema.json` for the schema this build was generated from.

## Install

Install the provider package with the Crossplane v2 CLI:

```bash
crossplane xpkg install provider ghcr.io/getbusbar/provider-busbar:v0.2.0
```

Or apply the bundled install manifest, which also creates a `DeploymentRuntimeConfig` with a 90s termination grace period:

```bash
kubectl apply -f examples/install.yaml
```

Set `terminationGracePeriodSeconds` to at least 90 in the provider's `DeploymentRuntimeConfig` pod template, to match the manager's graceful shutdown timeout. On `SIGTERM`, this gives the manager time to finish publishing the connection Secret and to revoke an unpublished VirtualKey if publication fails.

## Configuration

Create a `ProviderConfig` that references a `Secret` holding your Busbar admin credentials:

```bash
cp examples/cluster/providerconfig/secret.yaml.tmpl examples/cluster/providerconfig/secret.yaml
# edit secret.yaml (git-ignored) and put in your endpoint and admin token
kubectl apply -f examples/cluster/providerconfig/secret.yaml
kubectl apply -f examples/cluster/providerconfig/providerconfig.yaml
```

### Credential JSON

| Key | Required | Notes |
|---|---|---|
| `endpoint` | yes | Busbar admin API endpoint. Use HTTPS in production (mandatory for namespaced `ProviderConfig`s). |
| `token` | yes | Busbar admin token. |
| `client_cert_pem` | no | Client certificate for mTLS. |
| `client_key_pem` | no | Client private key for mTLS. |
| `ca_cert_pem` | no | CA bundle used to verify the gateway. |
| `insecure` | no | A JSON boolean. The legacy strings `"true"`/`"false"` and `"1"`/`"0"` are also accepted. |

### Credential sources

- **Cluster-scoped `ProviderConfig` or `ClusterProviderConfig`:**
  - Set `spec.credentials.source: None` to read `BUSBAR_ENDPOINT` and `BUSBAR_ADMIN_TOKEN` from the provider process environment.
  - If a cluster-owned Secret omits `endpoint` or `token`, that value also comes from the environment.
- **Namespaced `ProviderConfig`:** it must use `source: Secret`, and its credentials must set both `endpoint` and `token`. This means it never reaches the provider process environment or filesystem. The Secret is always read from the ProviderConfig's own namespace: `secretRef.namespace` must equal that namespace, and any other value is rejected.
  - **Endpoint restrictions:** namespaced `ProviderConfig` endpoints must use `https` only, with no path, query, fragment, or userinfo, and must resolve to a public IP address (private, loopback, link-local, and reserved IPs, as well as `localhost`, `.local`, `.svc`, `.cluster.local`, and metadata hostnames are rejected at setup and dial time). You can optionally further restrict permitted endpoints with the `BUSBAR_ALLOWED_ENDPOINT_HOSTS` environment variable on the provider pod (comma-separated exact hostnames or `.domain` suffixes).

### Namespace access

`ClusterProviderConfig.spec.allowedNamespaces` defaults to denying all namespaces. During upgrade, populate it on existing ClusterProviderConfigs with the namespaces that already use them. Use `"*"` only for deliberate cluster-wide access. [Example ClusterProviderConfig](examples/namespaced/providerconfig/clusterproviderconfig.yaml)

To drain an individual VirtualKey or Hook after revoking namespace access:

1. A cluster administrator adds the object's Kubernetes UID and its existing Busbar identity to `spec.deletionGrants`, as `resourceUID` and `externalName`.
2. The grant applies during external deletion while the object references that ClusterProviderConfig.
3. Remove the grant after cleanup.

While a ProviderConfig is terminating, external cleanup requires an existing usage bound to that ProviderConfig's UID.

### Management policies

With `--no-enable-management-policies`, Crossplane Runtime accepts only the default (`["*"]`) or empty (`[]`) `spec.managementPolicies`. It intentionally rejects non-default policies such as `["Observe"]`, so that read-only resources are not silently promoted to read-write. Reset any non-default `spec.managementPolicies` before you disable management policies.

## Usage

```bash
kubectl apply -f examples/cluster/busbar/virtualkey.yaml
kubectl apply -f examples/cluster/busbar/hook.yaml
kubectl apply -f examples/cluster/busbar/config.yaml
```

### VirtualKey

- **Connection Secret:** set `spec.writeConnectionSecretToRef` before you create a VirtualKey, because Busbar returns the credential only once, when the key is minted. An observe-only resource can omit the Secret reference.
- **Immutable fields:** VirtualKey names, allowed pools, `expiresAt`, `expiresIn`, `labels`, and AWS credential issuance cannot be changed.
- **Replacing a VirtualKey:**
  1. Create a second managed resource with the desired settings and a new Secret.
  2. Move consumers to the new key.
  3. Delete the original with external deletion enabled.

### Hook

- **Immutable fields:** Hook identity and access grants (kind, prompt, and user) cannot be changed.
- **Replacing a Hook that must keep its external name:**
  1. Delete the original with external deletion enabled.
  2. Wait until it is gone.
  3. Create its replacement.

### Config

To adopt an existing Config singleton, set the `crossplane.io/external-name: config` annotation explicitly. A new Config without the annotation applies its document during creation.

New namespaced `Hook` resources initialize `crossplane.io/external-name` to `<namespace>.<name>` so separate namespaces sharing a `ClusterProviderConfig` cannot collide. Busbar limits Hook names to 256 characters, so a namespaced Hook whose `<namespace>.<name>` would be longer is rejected until you shorten its name or set an explicit external name. To adopt a pre-existing gateway Hook whose name does not start with `<namespace>.`, set both `crossplane.io/external-name: <gateway-hook-name>` and `busbar.crossplane.io/adopt-existing-hook: "true"`. Pre-existing managed `Hook` resources that already carry `crossplane.io/external-create-succeeded` with their legacy `metadata.name` or `<namespace>-<name>` external name continue to reconcile across upgrades.

### Interrupted creates

`VirtualKey` creation detaches its `terraform apply`, connection Secret publication, and unpublished-key rollback from `SIGTERM` cancellation within a bounded shutdown window (within the 90s graceful shutdown grace period). `SIGKILL` or exceeding those bounds can still interrupt rollback; if the workspace is then lost, the minted key is left orphaned.

Before you retry an interrupted create:

1. Inspect `GET /api/v1/admin/keys` and check whether the key was minted.
2. Revoke any unpublished key on the gateway.
3. Clear the managed resource's `crossplane.io/external-create-pending` annotation to allow a retry.

If the detached `terraform apply` itself runs out of time, the gateway may have minted a key that Terraform never recorded. The provider then sets `busbar.crossplane.io/create-outcome-unknown` on the VirtualKey and refuses further creates. Check the gateway as in steps 1 and 2, then remove that annotation to allow a retry.

## Upgrading from 1.5.5

- **ClusterProviderConfig access:** `spec.allowedNamespaces` now defaults to denying all namespaces. Before you upgrade, list on each existing ClusterProviderConfig the namespaces that already use it (see [Namespace access](#namespace-access)).
- **ProviderConfig usage binding:** after upgrading, let managed resources reconcile against their active ProviderConfig to record the usage binding before you delete that ProviderConfig. External cleanup during ProviderConfig termination requires that binding.
- **AWS credential issuance:**
  1. For each existing VirtualKey created with `issueAwsCredential: true`, wait until it reports a nonempty `status.atProvider.issuedPublicId`.
  2. In the same provider block of the existing manifest, replace `issueAwsCredential: true` with `issue: sigv4`.
  3. Apply it in place. The existing key and its connection Secret are preserved.
- **Hooks:** the legacy `webhook` and `socket` fields are unsupported. Hooks must reference a signed hook plugin installed on the gateway through `module`.
- **Applied sensitive-input digests:** `busbar.crossplane.io/applied-sensitive-sha256` now holds an HMAC-SHA256 keyed by the admin credentials, not a plain SHA-256 of the Secret value. After the upgrade, or after rotating the admin token or client key, each Hook and Config re-applies its Secret-backed input once, the next time its workspace is rebuilt (for example after a provider restart), and records the new digest.
- **Namespaced ProviderConfig Secret namespace:** a `spec.credentials.secretRef.namespace` that differs from the ProviderConfig's own namespace is now rejected instead of silently ignored. Set it to the ProviderConfig's namespace.
- **VirtualKey `enabled`:** the provider no longer copies the observed `enabled` value into `spec.forProvider`, so a key disabled directly on the gateway stays disabled. Earlier versions may already have written `enabled: true` to existing VirtualKeys, and that value still re-enables the key. Remove `spec.forProvider.enabled` from each VirtualKey where you did not set it on purpose.

## Building & Testing

The build uses the Crossplane `build` submodule (in `build/`) and Upjet code generation.

```bash
make submodules       # sync the build submodule
make generate         # regenerate CRDs + controllers from config/schema.json
make build            # build the provider binary
make run              # run the provider out-of-cluster
go test ./...         # unit tests
```

### Running out of cluster

`make run` uses your kubeconfig and disables webhooks. Each workspace runs `terraform init`, which needs the provider from a filesystem mirror because no registry release exists. Point `TF_CLI_CONFIG_FILE` at a config like `cluster/images/provider-busbar/terraformrc.hcl`, whose mirror holds the binary built by `scripts/build_terraform_provider.sh`.

### Schema generation

- `make generate` rebuilds `config/schema.json` with `terraform providers schema`, against the provider compiled from `TERRAFORM_PROVIDER_REF`. No registry release is needed.
- The committed `config/schema.json` was exported with:
  - Terraform 1.5.7
  - the protocol 6 provider built from Terraform provider commit `d0d57c8c52c033755857e2f9b2595590f1eb6fbc`
- Its SHA-256 is `666fb52c59e26b72a3df79b235b869099f7db2177a7c8eea596545308c678fa3`.
- `make generate` uses the same checked source build through a Terraform 1.5.7 development override, and reads docs from that checkout.
- Put the configured Go version on `PATH` before generating. Automatic toolchain downloads are disabled.

### Image builds

Image builds compile the exact `TERRAFORM_PROVIDER_REF` commit configured in `Makefile`, using immutable module locks and the pinned Go toolchain. The filesystem mirror keeps its local provider selection version, so no external registry release is required.

### End-to-end tests

`make e2e` deploys the provider into a kind control plane and runs Uptest. Set two variables first:

- `UPTEST_EXAMPLE_LIST`: a comma-separated list of example manifests.
- `UPTEST_CLOUD_CREDENTIALS`: the [credential JSON](#credential-json).

## Publishing

Release packages (`.xpkg`) and multi-arch provider images must be built, signed, and published from protected release CI rather than unsigned manual pushes:

1. Build multi-arch provider images (`make build`) and the Crossplane package (`make xpkg.build`) from a protected release tag (`vX.Y.Z`) with digest-pinned base images and the pinned `TERRAFORM_PROVIDER_REF`.
2. Push the image and `.xpkg` to `ghcr.io/getbusbar/provider-busbar:vX.Y.Z` (and `xpkg.upbound.io/getbusbar/provider-busbar:vX.Y.Z` when publishing to Upbound Marketplace), recording the immutable OCI digest.
3. Sign the published digest with `cosign sign` (keyless OIDC or release KMS key) and attach SLSA build provenance (`cosign attest --type slsaprovenance`), so consumers can verify the package before installing:
   ```sh
   cosign verify ghcr.io/getbusbar/provider-busbar@sha256:<digest>
   ```

The provider image must embed the `terraform-provider-busbar` binary in its filesystem mirror (see `cluster/images/provider-busbar/`).

## License

Apache-2.0. See [LICENSE](LICENSE).
