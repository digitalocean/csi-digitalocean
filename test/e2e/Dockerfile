# Copyright 2022 DigitalOcean
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

### base build containers
FROM golang:1.27.5 AS builder

RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install --yes --no-install-recommends rsync
RUN mkdir -p /go/src/k8s.io
WORKDIR /go/src/k8s.io

### Kubernetes 1.38
FROM builder AS tests-1.38
ARG KUBE_VERSION_1_38=1.38.0
ARG KUBE_VERSION_1_38_E2E_BIN_SHA256_CHECKSUM=62f147458cbeb3ad914bc896f52d21aa6973bd94108d029e97266595cf021127

RUN curl --fail --location https://dl.k8s.io/v${KUBE_VERSION_1_38}/kubernetes-test-linux-amd64.tar.gz | tar xvzf - --strip-components 3 kubernetes/test/bin/e2e.test kubernetes/test/bin/ginkgo
RUN echo "${KUBE_VERSION_1_38_E2E_BIN_SHA256_CHECKSUM}" e2e.test | sha256sum --check
RUN cp e2e.test /e2e.1.38.test
RUN cp ginkgo /ginkgo-1.38

### Kubernetes 1.37
FROM builder AS tests-1.37
ARG KUBE_VERSION_1_37=1.37.2
ARG KUBE_VERSION_1_37_E2E_BIN_SHA256_CHECKSUM=dc87e22ca81700ca6ecd7dcd59637a95343763f219f7e18311998eca4d1f0e49

RUN curl --fail --location https://dl.k8s.io/v${KUBE_VERSION_1_37}/kubernetes-test-linux-amd64.tar.gz | tar xvzf - --strip-components 3 kubernetes/test/bin/e2e.test kubernetes/test/bin/ginkgo
RUN echo "${KUBE_VERSION_1_37_E2E_BIN_SHA256_CHECKSUM}" e2e.test | sha256sum --check
RUN cp e2e.test /e2e.1.37.test
RUN cp ginkgo /ginkgo-1.37

### Kubernetes 1.36
FROM builder AS tests-1.36
ARG KUBE_VERSION_1_36=1.36.0
ARG KUBE_VERSION_1_36_E2E_BIN_SHA256_CHECKSUM=5c4749b700338d52961fc140850fbb0bc2e71c4880be0d8a20e0993a9aeece82

RUN curl --fail --location https://dl.k8s.io/v${KUBE_VERSION_1_36}/kubernetes-test-linux-amd64.tar.gz | tar xvzf - --strip-components 3 kubernetes/test/bin/e2e.test kubernetes/test/bin/ginkgo
RUN echo "${KUBE_VERSION_1_36_E2E_BIN_SHA256_CHECKSUM}" e2e.test | sha256sum --check
RUN cp e2e.test /e2e.1.36.test
RUN cp ginkgo /ginkgo-1.36

### Kubernetes 1.35
FROM builder AS tests-1.35
ARG KUBE_VERSION_1_35=1.35.0
ARG KUBE_VERSION_1_35_E2E_BIN_SHA256_CHECKSUM=537c443fbba3c2dde59ef04ff413226ff70a938647958fd9f6865e5602b8f207

RUN curl --fail --location https://dl.k8s.io/v${KUBE_VERSION_1_35}/kubernetes-test-linux-amd64.tar.gz | tar xvzf - --strip-components 3 kubernetes/test/bin/e2e.test kubernetes/test/bin/ginkgo
RUN echo "${KUBE_VERSION_1_35_E2E_BIN_SHA256_CHECKSUM}" e2e.test | sha256sum --check
RUN cp e2e.test /e2e.1.35.test
RUN cp ginkgo /ginkgo-1.35

FROM golang:1.27.5 AS tools
# See comment at the bottom on why we need tini.
ARG TINI_VERSION=0.19.0
# doctl is needed to support clusters that had their kubeconfig fetched via the
# CLI because those leverage a kubeconfig authentication plugin based on doctl.
ARG DOCTL_VERSION=1.168.0

RUN curl --fail --location --output /tini https://github.com/krallin/tini/releases/download/v${TINI_VERSION}/tini
RUN chmod u+x /tini

RUN curl --fail --location https://github.com/digitalocean/doctl/releases/download/v${DOCTL_VERSION}/doctl-${DOCTL_VERSION}-linux-amd64.tar.gz | tar -xzv
RUN cp doctl /

RUN curl --fail --location --remote-name https://storage.googleapis.com/kubernetes-release/release/$(curl --fail --silent https://storage.googleapis.com/kubernetes-release/release/stable.txt)/bin/linux/amd64/kubectl
RUN chmod u+x kubectl
RUN cp kubectl /

### final test container
FROM bitnami/minideb:bookworm AS runtime
# Certificates needed to trust the CA for any HTTPS connections to the DO API.
RUN apt-get update && \
    DEBIAN_FRONTEND=noninteractive apt-get install --yes --no-install-recommends ca-certificates
COPY --from=tests-1.38 /e2e.1.38.test /
COPY --from=tests-1.38 /ginkgo-1.38 /usr/local/bin
COPY --from=tests-1.37 /e2e.1.37.test /
COPY --from=tests-1.37 /ginkgo-1.37 /usr/local/bin
COPY --from=tests-1.36 /e2e.1.36.test /
COPY --from=tests-1.36 /ginkgo-1.36 /usr/local/bin
COPY --from=tests-1.35 /e2e.1.35.test /
COPY --from=tests-1.35 /ginkgo-1.35 /usr/local/bin
COPY --from=tools /tini /sbin/
COPY --from=tools /doctl /usr/local/bin/
COPY --from=tools /kubectl /usr/local/bin/

COPY cleanup-clusters.sh /

# Docker comes with built-in tini support (--init parameter) but does not allow
# to enable child process group killing
# (https://github.com/krallin/tini#process-group-killing) via "-g". We need this
# since our entrypoint script spawns child processes during multiple invocations
# of ginkgo. The usual approach of using "exec" to replace the shell does not
# work here as that would terminate the script prematurely.
# We also enable subreaping (https://github.com/krallin/tini#subreaping) to fix
# a startup warning.
# See also https://hynek.me/articles/docker-signals/ for the usual pid 1
# gotchas.
ENTRYPOINT ["/sbin/tini", "-g", "-s", "--", "/run-versioned-e2e-tests.sh"]
COPY run-versioned-e2e-tests.sh /
