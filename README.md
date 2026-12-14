# provider-busbar

A [Crossplane](https://crossplane.io) provider for **busbar**, the LLM gateway
admin API, generated with [Upjet](https://github.com/crossplane/upjet) from the
[`getbusbar/busbar`](https://github.com/GetBusbar/terraform-provider-busbar)
Terraform provider (`terraform-plugin-framework`, protocol 6).

It manages busbar governance objects as Kubernetes custom resources and
reconciles them through the busbar admin API using the upstream Terraform
provider as the runtime engine.

## Managed resources

| Kind         | API group                     | Terraform resource   | Purpose |
|--------------|-------------------------------|----------------------|---------|
| `VirtualKey` | `busbar.busbar.crossplane.io` | `busbar_virtual_key` | Pool-scoped governance key; its bearer token is returned once, as a connection secret. |
| `Hook`       | `busbar.busbar.crossplane.io` | `busbar_hook`        | Routing hook backed by a signed hook plugin installed on the gateway (`module`); the legacy `webhook` and `socket` fields are unsupported since busbar 1.5. |
| `Config`     | `busbar.busbar.crossplane.io` | `busbar_config`      | The gateway's full configuration document, applied wholesale. A per-gateway singleton: manage at most one; deleting it leaves the applied configuration in place. |

Both the cluster-scoped (`busbar.busbar.crossplane.io`) and namespaced
(`busbar.busbar.m.crossplane.io`) API groups are generated, following the current
Upjet v2 dual-scope provider layout.

The read-only `busbar_info` Terraform data source is intentionally not exposed:
Crossplane models managed (writable) resources, not data sources.

## Provider engine: Terraform CLI runtime

busbar's Terraform provider is built on the **terraform-plugin-framework**
(protocol 6). Upjet's native Go-schema bridge for framework resources requires
importing the provider's `fwprovider.Provider` object at code-generation time,
but busbar's provider factory lives in an `internal/` package and is not
importable by third parties. This provider therefore uses Upjet's
**CLI / native-runner runtime path**: resources are generated from the
provider's published schema (`config/schema.json`, produced by
`terraform providers schema -json`) and reconciled by driving the actual
`terraform-provider-busbar` binary at runtime. This path is agnostic to whether
the upstream provider uses SDKv2 or the plugin framework.

See `config/provider.go` for the wiring and `config/schema.json` for the schema
this build was generated from.

## Install

```bash
kubectl crossplane install provider ghcr.io/getbusbar/provider-busbar:v0.1.0
```

Then create a `ProviderConfig` referencing a `Secret` with your busbar admin
credentials:

```bash
cp examples/cluster/providerconfig/secret.yaml.tmpl examples/cluster/providerconfig/secret.yaml
# edit secret.yaml (git-ignored) and put in your endpoint and admin token
kubectl apply -f examples/cluster/providerconfig/secret.yaml
kubectl apply -f examples/cluster/providerconfig/providerconfig.yaml
```

The credential JSON accepts: `endpoint` (required), `token` (required),
`client_cert_pem`, `client_key_pem`, `ca_cert_pem`, `insecure` (a JSON boolean;
legacy `"true"`/`"false"` and `"1"`/`"0"` strings are also accepted).

For a cluster-scoped `ProviderConfig` or `ClusterProviderConfig`, set
`spec.credentials.source: None` to use `BUSBAR_ENDPOINT` and
`BUSBAR_ADMIN_TOKEN` from the provider process environment; a cluster-owned
Secret that omits `endpoint` or `token` also takes that value from the
environment. A namespaced `ProviderConfig` must use `source: Secret`, and its
credentials must set both `endpoint` and `token`, so it never reaches the
provider process environment or filesystem.

`ClusterProviderConfig.spec.allowedNamespaces` defaults to denying all
namespaces. During upgrade, populate it on existing ClusterProviderConfigs
with the namespaces that already use them. Use `"*"` only for deliberate
cluster-wide access. [Example ClusterProviderConfig](examples/namespaced/providerconfig/clusterproviderconfig.yaml)

To drain an individual VirtualKey or Hook after revoking namespace access,
a cluster administrator can add its Kubernetes UID and existing Busbar
identity to `spec.deletionGrants` as `resourceUID` and `externalName`.
The grant applies during external deletion while the object references that
ClusterProviderConfig. Remove the grant after cleanup.

While a ProviderConfig is terminating, external cleanup requires an existing
usage bound to that ProviderConfig's UID. After upgrading, let managed
resources reconcile against their active ProviderConfig to record that binding
before deleting the ProviderConfig.

## Usage

```bash
kubectl apply -f examples/cluster/busbar/virtualkey.yaml
kubectl apply -f examples/cluster/busbar/hook.yaml
kubectl apply -f examples/cluster/busbar/config.yaml
```

Set `spec.writeConnectionSecretToRef` before creating a VirtualKey. Busbar
returns the credential once, at mint time. An observe-only resource can omit
the Secret reference.

VirtualKey names, allowed pools, and AWS credential issuance are immutable.
Hook identity and access grants (kind, prompt, and user) are immutable. To
replace a VirtualKey, create a second managed resource with the desired
settings and a new Secret, move consumers to it, then delete the original
with external deletion enabled. For a Hook that must keep its external name,
delete the original with external deletion enabled, wait until it is gone,
then create its replacement.

After upgrading the provider from 1.5 to 1.6, wait until an existing
VirtualKey created with `issueAwsCredential: true` reports a nonempty
`status.atProvider.issuedPublicId`. Then replace `issueAwsCredential: true`
with `issue: sigv4` in the same provider block of the existing manifest and
apply it in place. The existing key and its connection Secret are preserved.

Set `terminationGracePeriodSeconds` to at least 60 in the provider's
DeploymentRuntimeConfig pod template to match the manager's graceful shutdown
timeout. On `SIGTERM`, this gives the manager time to finish connection Secret
publication and revoke an unpublished VirtualKey if publication fails.

`SIGTERM` cancels an in-flight `terraform apply`; `SIGKILL` can also interrupt
rollback, leaving an orphaned key if the workspace is lost. Before retrying an
interrupted create, inspect `GET /api/v1/admin/keys` and verify whether the key
was minted. Revoke any unpublished key on the gateway before clearing the
managed resource's `crossplane.io/external-create-pending` annotation to allow
a retry.

When `--enable-management-policies=false`, Crossplane Runtime accepts only
default (`["*"]`) or empty (`[]`) `spec.managementPolicies` and intentionally
rejects non-default policies (such as `["Observe"]`) so read-only resources are
not silently promoted to read-write. Reset any non-default
`spec.managementPolicies` before disabling the flag.

To adopt an existing Config singleton, set the
`crossplane.io/external-name: config` annotation explicitly. A new Config
without the annotation applies its document during creation.

## Developing

The build uses the Crossplane `build` submodule (in `build/`) and Upjet codegen.

```bash
make submodules       # sync the build submodule
make generate         # regenerate CRDs + controllers from config/schema.json
make build            # build the provider binary
make run              # run the provider out-of-cluster
```

`make run` uses your kubeconfig and disables webhooks. Each workspace runs
`terraform init`, which needs the provider from a filesystem mirror (no registry
release exists): point `TF_CLI_CONFIG_FILE` at a config like
`cluster/images/provider-busbar/terraformrc.hcl` whose mirror holds the binary
built by `scripts/build_terraform_provider.sh`.

`make generate` rebuilds `config/schema.json` with `terraform providers schema`
against the provider compiled from `TERRAFORM_PROVIDER_REF` (no registry release
is needed).
The committed `config/schema.json` was exported with Terraform 1.5.7 and the
protocol 6 provider built from Terraform provider commit
`d0d57c8c52c033755857e2f9b2595590f1eb6fbc`. Its SHA-256 is
`666fb52c59e26b72a3df79b235b869099f7db2177a7c8eea596545308c678fa3`.
Image builds compile the exact `TERRAFORM_PROVIDER_REF` commit configured in
`Makefile`, using immutable module locks and the pinned Go toolchain. The
filesystem mirror retains its local provider selection version; this does not
require an external registry release.
`make generate` uses the same checked source build through a Terraform 1.5.7
development override and reads docs from that checkout. Put the configured
Go version on `PATH` before generating; automatic toolchain downloads are disabled.

End-to-end example tests run locally with `make e2e`, which deploys the provider
into a kind control plane and runs Uptest. Set `UPTEST_EXAMPLE_LIST` to a
comma-separated list of example manifests and `UPTEST_CLOUD_CREDENTIALS` to the
credential JSON described above.

## Publishing

To publish to the Upbound Marketplace / an OCI registry:

1. `make build` (multi-arch provider images).
2. `make xpkg.build` to build the Crossplane package (`.xpkg`).
3. Push with `up xpkg push` (or `crossplane xpkg push`) to
   `xpkg.upbound.io/getbusbar/provider-busbar:vX.Y.Z` or
   `ghcr.io/getbusbar/provider-busbar:vX.Y.Z`.

Pushing requires a registry login (`XPKG_ACCESS_ID` / `XPKG_TOKEN` for Upbound,
or a token with `packages:write` for ghcr.io). The provider image must also embed the `terraform-provider-busbar` binary in its filesystem
mirror (see `cluster/images/provider-busbar/`).

## License

Apache-2.0. See [LICENSE](LICENSE).
