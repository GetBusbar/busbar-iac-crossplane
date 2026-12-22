# ====================================================================================
# Setup Project

PROJECT_NAME ?= provider-busbar
PROJECT_REPO ?= github.com/GetBusbar/busbar-iac-crossplane
GO_PROJECT := github.com/GetBusbar/busbar-iac-crossplane

export TERRAFORM_VERSION ?= 1.5.7

# Do not allow a version of terraform greater than 1.5.x, due to versions 1.6+ being
# licensed under BSL, which is not permitted.
TERRAFORM_VERSION_VALID := $(shell [ "$(TERRAFORM_VERSION)" = "`printf "$(TERRAFORM_VERSION)\n1.6" | sort -V | head -n1`" ] && echo 1 || echo 0)

# The busbar Terraform provider (terraform-plugin-framework / protocol 6).
# The filesystem mirror uses the local selection version 0.1.0. Image builds
# compile the exact upstream source revision below; no registry release is needed.
# The generation pipeline reads its actual schema (config/schema.json).
export TERRAFORM_PROVIDER_SOURCE ?= getbusbar/busbar
export TERRAFORM_PROVIDER_REPO ?= https://github.com/GetBusbar/terraform-provider-busbar
# Tenant egress relies on this revision's admin HTTP client refusing redirects
# (CheckRedirect returns http.ErrUseLastResponse): Go bypasses HTTP(S)_PROXY for
# loopback targets, so a followed redirect could skip the egress proxy.
# Re-verify this whenever the ref changes.
export TERRAFORM_PROVIDER_REF ?= d0d57c8c52c033755857e2f9b2595590f1eb6fbc
export TERRAFORM_PROVIDER_GO_VERSION ?= 1.26.11
export TERRAFORM_PROVIDER_VERSION ?= 0.1.0
export TERRAFORM_NATIVE_PROVIDER_BINARY ?= terraform-provider-busbar_v$(TERRAFORM_PROVIDER_VERSION)
export TERRAFORM_DOCS_PATH ?= docs/resources


PLATFORMS ?= linux_amd64 linux_arm64

# -include will silently skip missing files, which allows us
# to load those files with a target in the Makefile. If only
# "include" was used, the make command would fail and refuse
# to run a target until the include commands succeeded.
-include build/makelib/common.mk

# ====================================================================================
# Setup Output

-include build/makelib/output.mk

# ====================================================================================
# Setup Go

# Set a sane default so that the nprocs calculation below is less noisy on the initial
# loading of this file
NPROCS ?= 1

# each of our test suites starts a kube-apiserver and running many test suites in
# parallel can lead to high CPU utilization. by default we reduce the parallelism
# to half the number of CPU cores.
GO_TEST_PARALLEL := $(shell n=$$(( $(NPROCS) / 2 )); if [ $$n -lt 1 ]; then n=1; fi; echo $$n)

GO_REQUIRED_VERSION ?= 1.26
GOLANGCILINT_VERSION ?= 2.12.1
GO_STATIC_PACKAGES = $(GO_PROJECT)/cmd/provider $(GO_PROJECT)/cmd/generator
GO_LDFLAGS += -X $(GO_PROJECT)/internal/version.Version=$(VERSION)
GO_SUBDIRS += cmd internal apis
-include build/makelib/golang.mk

# ====================================================================================
# Setup Kubernetes tools

KIND_VERSION = v0.31.0
UPTEST_VERSION = v2.2.0
CROSSPLANE_CLI_VERSION = v2.2.1
# for e2e testing
CROSSPLANE_VERSION = 2.2.1
-include build/makelib/k8s_tools.mk

# ====================================================================================
# Setup Images

REGISTRY_ORGS ?= ghcr.io/getbusbar
IMAGES = $(PROJECT_NAME)
-include build/makelib/imagelight.mk

# ====================================================================================
# Setup XPKG

XPKG_REG_ORGS ?= ghcr.io/getbusbar
# NOTE(hasheddan): skip promoting on xpkg.crossplane.io as channel tags are
# inferred.
XPKG_REG_ORGS_NO_PROMOTE ?= ghcr.io/getbusbar
XPKGS = $(PROJECT_NAME)
-include build/makelib/xpkg.mk

# ====================================================================================
# Fallthrough

# run `make help` to see the targets and options

# We want submodules to be set up the first time `make` is run.
# We manage the build/ folder and its Makefiles as a submodule.
# The first time `make` is run, the includes of build/*.mk files will
# all fail, and this target will be run. The next time, the default as defined
# by the includes will be run instead.
fallthrough: submodules
	@echo Initial setup complete. Running make again . . .
	@make

# NOTE(hasheddan): we force image building to happen prior to xpkg build so that
# we ensure image is present in daemon.
xpkg.build.provider-busbar: do.build.images

# NOTE(hasheddan): we ensure up is installed prior to running platform-specific
# build steps in parallel to avoid encountering an installation race condition.
build.init: $(UP) $(CROSSPLANE_CLI) check-terraform-version

# ====================================================================================
# Setup Terraform for fetching provider schema
TERRAFORM := $(TOOLS_HOST_DIR)/terraform-$(TERRAFORM_VERSION)
# SHA-256 of the Terraform 1.5.7 archives, from HashiCorp's signed
# terraform_1.5.7_SHA256SUMS. Update these together with TERRAFORM_VERSION and the
# digests in cluster/images/provider-busbar/Dockerfile; any other version fails.
TERRAFORM_SHA256_darwin_amd64 := b310ec0e626e9799000cfc8e30247cd827cf7f8030c8e0400257c7f111e93537
TERRAFORM_SHA256_darwin_arm64 := db7c33eb1a446b73a443e2c55b532845f7b70cd56100bec4c96f15cfab5f50cb
TERRAFORM_SHA256_linux_amd64 := c0ed7bc32ee52ae255af9982c8c88a7a4c610485cf1d55feeb037eab75fa082c
TERRAFORM_SHA256_linux_arm64 := f4b4ad7c6b6088960a667e34495cae490fb072947a9ff266bf5929f5333565e4
TERRAFORM_WORKDIR := $(abspath $(WORK_DIR)/terraform)
export TERRAFORM_PROVIDER_SCHEMA := $(TERRAFORM_WORKDIR)/provider-schema.json
export TERRAFORM_PROVIDER_WORKDIR := $(abspath $(WORK_DIR)/$(TERRAFORM_PROVIDER_SOURCE))
TERRAFORM_PROVIDER_LOCAL_BINARY := $(abspath $(WORK_DIR)/terraform-provider-bin/$(TERRAFORM_NATIVE_PROVIDER_BINARY))
TERRAFORM_PROVIDER_DEV_CONFIG := $(TERRAFORM_WORKDIR)/dev.tfrc

check-terraform-version:
ifneq ($(TERRAFORM_VERSION_VALID),1)
	$(error invalid TERRAFORM_VERSION $(TERRAFORM_VERSION), must be less than 1.6.0 since that version introduced a not permitted BSL license)
endif

$(TERRAFORM): check-terraform-version
	@$(INFO) installing terraform $(HOSTOS)-$(HOSTARCH)
	@rm -rf $(TOOLS_HOST_DIR)/tmp-terraform
	@mkdir -p $(TOOLS_HOST_DIR)/tmp-terraform
	@curl -fsSL https://releases.hashicorp.com/terraform/$(TERRAFORM_VERSION)/terraform_$(TERRAFORM_VERSION)_$(SAFEHOST_PLATFORM).zip -o $(TOOLS_HOST_DIR)/tmp-terraform/terraform.zip
	@test -n "$(TERRAFORM_SHA256_$(SAFEHOST_PLATFORM))" || { echo "no pinned SHA-256 for terraform $(TERRAFORM_VERSION) on $(SAFEHOST_PLATFORM)" >&2; exit 1; }
	@printf '%s  %s\n' "$(TERRAFORM_SHA256_$(SAFEHOST_PLATFORM))" "$(TOOLS_HOST_DIR)/tmp-terraform/terraform.zip" | shasum -a 256 -c -
	@unzip $(TOOLS_HOST_DIR)/tmp-terraform/terraform.zip -d $(TOOLS_HOST_DIR)/tmp-terraform
	@mv $(TOOLS_HOST_DIR)/tmp-terraform/terraform $(TERRAFORM)
	@rm -fr $(TOOLS_HOST_DIR)/tmp-terraform
	@$(OK) installing terraform $(HOSTOS)-$(HOSTARCH)

terraform-provider.source:
	@GOOS="$$(GOTOOLCHAIN=local go env GOHOSTOS)" GOARCH="$$(GOTOOLCHAIN=local go env GOHOSTARCH)" scripts/build_terraform_provider.sh "$(TERRAFORM_PROVIDER_WORKDIR)" "$(TERRAFORM_PROVIDER_LOCAL_BINARY)"

$(TERRAFORM_PROVIDER_SCHEMA): $(TERRAFORM) terraform-provider.source
	@$(INFO) generating provider schema from $(TERRAFORM_PROVIDER_REF)
	@mkdir -p $(TERRAFORM_WORKDIR)
	@printf '%s\n' '{"terraform":{"required_providers":{"busbar":{"source":"$(TERRAFORM_PROVIDER_SOURCE)","version":"$(TERRAFORM_PROVIDER_VERSION)"}},"required_version":"$(TERRAFORM_VERSION)"}}' > $(TERRAFORM_WORKDIR)/main.tf.json
	@printf '%s\n' 'provider_installation {' '  dev_overrides {' '    "$(TERRAFORM_PROVIDER_SOURCE)" = "$(dir $(TERRAFORM_PROVIDER_LOCAL_BINARY))"' '  }' '  direct {}' '}' > $(TERRAFORM_PROVIDER_DEV_CONFIG)
	@TF_CLI_CONFIG_FILE="$(TERRAFORM_PROVIDER_DEV_CONFIG)" $(TERRAFORM) -chdir=$(TERRAFORM_WORKDIR) providers schema -json > $(TERRAFORM_PROVIDER_SCHEMA).tmp 2> $(TERRAFORM_WORKDIR)/terraform-logs.txt \
		|| { cat $(TERRAFORM_WORKDIR)/terraform-logs.txt >&2; rm -f $(TERRAFORM_PROVIDER_SCHEMA).tmp; $(FAIL); }
	@mv $(TERRAFORM_PROVIDER_SCHEMA).tmp $(TERRAFORM_PROVIDER_SCHEMA)
	@$(OK) generating provider schema from $(TERRAFORM_PROVIDER_REF)

pull-docs: terraform-provider.source
	@test -d "$(TERRAFORM_PROVIDER_WORKDIR)/$(TERRAFORM_DOCS_PATH)" || { echo "missing provider docs at $(TERRAFORM_PROVIDER_WORKDIR)/$(TERRAFORM_DOCS_PATH)" >&2; exit 1; }

generate.init: $(TERRAFORM_PROVIDER_SCHEMA) pull-docs

.PHONY: $(TERRAFORM_PROVIDER_SCHEMA) terraform-provider.source pull-docs check-terraform-version
# ====================================================================================
# Targets

# Update the submodules, such as the common build scripts.
submodules:
	@git submodule sync
	@git submodule update --init --recursive

# This is for running out-of-cluster locally, and is for convenience. Webhooks
# are disabled because no serving certificates exist outside the cluster. Running
# this make target will print out the command which was used. For more control,
# try running the binary directly with different arguments.
run: go.build
	@$(INFO) Running Crossplane locally out-of-cluster . . .
	@# To see other arguments that can be provided, run the command with --help instead
	$(GO_OUT_DIR)/provider --debug --certs-dir=

# ====================================================================================
# End to End Testing
CROSSPLANE_NAMESPACE = crossplane-system
-include build/makelib/local.xpkg.mk
-include build/makelib/controlplane.mk

# This target requires the following environment variables to be set:
# - UPTEST_EXAMPLE_LIST, a comma-separated list of examples to test
#   To ensure the proper functioning of the end-to-end test resource pre-deletion hook, it is crucial to arrange your resources appropriately.
#   You can check the basic implementation here: https://github.com/crossplane/uptest/blob/main/internal/templates/03-delete.yaml.tmpl.
# - UPTEST_CLOUD_CREDENTIALS, the busbar credentials JSON (see README, e.g.
#   {"endpoint":"https://busbar-admin.internal:8081","token":"..."}). cluster/test/setup.sh
#   stores it in the provider-secret Secret used by the `default` ProviderConfig and
#   ClusterProviderConfig.
# - UPTEST_DATASOURCE_PATH (optional), please see https://github.com/crossplane/uptest#injecting-dynamic-values-and-datasource
uptest: $(UPTEST) $(KUBECTL) $(CHAINSAW) $(CROSSPLANE_CLI)
	@$(INFO) running automated tests
	@KUBECTL=$(KUBECTL) CHAINSAW=$(CHAINSAW) CROSSPLANE_CLI=$(CROSSPLANE_CLI) CROSSPLANE_NAMESPACE=$(CROSSPLANE_NAMESPACE) $(UPTEST) e2e "${UPTEST_EXAMPLE_LIST}" --data-source="${UPTEST_DATASOURCE_PATH}" --setup-script=cluster/test/setup.sh --default-conditions="Test" || $(FAIL)
	@$(OK) running automated tests

local-deploy: build controlplane.up local.xpkg.deploy.provider.$(PROJECT_NAME)
	@$(INFO) running locally built provider
	@$(KUBECTL) wait provider.pkg $(PROJECT_NAME) --for condition=Healthy --timeout 5m
	@$(KUBECTL) -n crossplane-system wait --for=condition=Available deployment --all --timeout=5m
	@$(OK) running locally built provider

e2e: local-deploy uptest

.PHONY: submodules fallthrough run

# ====================================================================================
# Special Targets

define CROSSPLANE_MAKE_HELP
Crossplane Targets:
    submodules            Update the submodules, such as the common build scripts.
    run                   Run crossplane locally, out-of-cluster. Useful for development.

endef
# The reason CROSSPLANE_MAKE_HELP is used instead of CROSSPLANE_HELP is because the crossplane
# binary will try to use CROSSPLANE_HELP if it is set, and this is for something different.
export CROSSPLANE_MAKE_HELP

crossplane.help:
	@echo "$$CROSSPLANE_MAKE_HELP"

help-special: crossplane.help

.PHONY: crossplane.help help-special
