ARG TERRAFORM_PROVIDER_GO_VERSION=1.26.12
FROM --platform=$BUILDPLATFORM golang:${TERRAFORM_PROVIDER_GO_VERSION}-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe AS terraform-provider-build

ARG TERRAFORM_PROVIDER_GO_VERSION
ARG TARGETOS
ARG TARGETARCH
ARG TERRAFORM_PROVIDER_REPO
ARG TERRAFORM_PROVIDER_REF
ARG TERRAFORM_PROVIDER_VERSION

RUN apk --no-cache add ca-certificates git
COPY --chmod=0755 build_terraform_provider.sh /usr/local/bin/build_terraform_provider.sh
RUN GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    /usr/local/bin/build_terraform_provider.sh /src /out/terraform-provider-busbar

# Unpack Terraform in its own stage so the release archive never lands in a
# layer of the runtime image.
FROM --platform=$BUILDPLATFORM alpine:3.23.4@sha256:5b10f432ef3da1b8d4c7eb6c487f2f5a8f096bc91145e68878dd4a5019afde11 AS terraform-download

ARG TERRAFORM_VERSION
ARG TARGETOS
ARG TARGETARCH
ARG TERRAFORM_SHA256_LINUX_AMD64=c0ed7bc32ee52ae255af9982c8c88a7a4c610485cf1d55feeb037eab75fa082c
ARG TERRAFORM_SHA256_LINUX_ARM64=f4b4ad7c6b6088960a667e34495cae490fb072947a9ff266bf5929f5333565e4

ADD https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_${TARGETOS}_${TARGETARCH}.zip /tmp/terraform.zip
RUN set -eu \
  && case "${TARGETOS}/${TARGETARCH}" in \
    linux/amd64) expected="${TERRAFORM_SHA256_LINUX_AMD64}" ;; \
    linux/arm64) expected="${TERRAFORM_SHA256_LINUX_ARM64}" ;; \
    *) echo "unsupported Terraform target ${TARGETOS}/${TARGETARCH}" >&2; exit 1 ;; \
  esac \
  && printf '%s  /tmp/terraform.zip\n' "${expected}" | sha256sum -c - \
  && mkdir -p /out \
  && unzip /tmp/terraform.zip terraform -d /out \
  && chmod 0755 /out/terraform

FROM alpine:3.23.4@sha256:5b10f432ef3da1b8d4c7eb6c487f2f5a8f096bc91145e68878dd4a5019afde11
RUN apk --no-cache add ca-certificates bash tini

ARG TARGETOS
ARG TARGETARCH

ADD "bin/${TARGETOS}_${TARGETARCH}/provider" /usr/local/bin/provider

ENV USER_ID=65532

# Setup Terraform environment

## Provider-dependent configuration
ARG TERRAFORM_VERSION
ARG TERRAFORM_PROVIDER_SOURCE
ARG TERRAFORM_PROVIDER_REF
ARG TERRAFORM_PROVIDER_VERSION
ARG TERRAFORM_NATIVE_PROVIDER_BINARY

## End of - Provider-dependent configuration

LABEL org.getbusbar.terraform-provider.revision=${TERRAFORM_PROVIDER_REF}

ENV PLUGIN_DIR=/terraform/provider-mirror/registry.terraform.io/${TERRAFORM_PROVIDER_SOURCE}/${TERRAFORM_PROVIDER_VERSION}/${TARGETOS}_${TARGETARCH}
ENV TF_CLI_CONFIG_FILE=/terraform/.terraformrc
ENV TF_FORK=0

# Create the tree owned by the runtime user first, so the files copied below
# are written once with their final owner instead of again by a later chown.
RUN mkdir -p ${PLUGIN_DIR} && chown -R ${USER_ID}:${USER_ID} /terraform

COPY --from=terraform-download /out/terraform /usr/local/bin/terraform
COPY --from=terraform-provider-build --chown=${USER_ID}:${USER_ID} --chmod=0755 /out/terraform-provider-busbar ${PLUGIN_DIR}/${TERRAFORM_NATIVE_PROVIDER_BINARY}
COPY --chown=${USER_ID}:${USER_ID} terraformrc.hcl ${TF_CLI_CONFIG_FILE}
# End of - Setup Terraform environment

# Provider controller needs these environment variable at runtime
ENV TERRAFORM_VERSION=${TERRAFORM_VERSION}
ENV TERRAFORM_PROVIDER_SOURCE=${TERRAFORM_PROVIDER_SOURCE}
ENV TERRAFORM_PROVIDER_VERSION=${TERRAFORM_PROVIDER_VERSION}
ENV TERRAFORM_NATIVE_PROVIDER_PATH=${PLUGIN_DIR}/${TERRAFORM_NATIVE_PROVIDER_BINARY}

USER ${USER_ID}
EXPOSE 8080

ENTRYPOINT ["/sbin/tini", "--", "provider"]
