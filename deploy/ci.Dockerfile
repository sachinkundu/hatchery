FROM node:22-bookworm-slim AS node

FROM golang:1.26-bookworm

ARG GOLANGCI_LINT_VERSION=v2.15.0
ARG SONAR_SCANNER_VERSION=8.5.0.16571

# Node.js runtime required by Forgejo/GitHub JS actions (e.g. actions/checkout).
COPY --from=node /usr/local/bin/node /usr/local/bin/node

RUN apt-get update \
    && apt-get install -y --no-install-recommends jq shellcheck unzip \
    && rm -rf /var/lib/apt/lists/*

# Install golangci-lint, complexity reporting tools, and Go security scanners.
RUN curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b /usr/local/bin "${GOLANGCI_LINT_VERSION}" \
    && go install github.com/fzipp/gocyclo/cmd/gocyclo@latest \
    && go install github.com/uudashr/gocognit/cmd/gocognit@latest \
    && go install golang.org/x/vuln/cmd/govulncheck@latest \
    && go install github.com/zricethezav/gitleaks/v8@latest \
    && mv /go/bin/gocyclo /go/bin/gocognit /go/bin/govulncheck /go/bin/gitleaks /usr/local/bin/ \
    && rm -rf /go/pkg /root/.cache

# Install Trivy for dependency, Dockerfile, and secret scanning (SARIF output for SonarQube).
RUN curl -sSfL https://raw.githubusercontent.com/aquasecurity/trivy/main/contrib/install.sh | sh -s -- -b /usr/local/bin

# Install SonarQube Scanner CLI (with bundled Linux x64 JRE).
RUN curl -sSfL "https://binaries.sonarsource.com/Distribution/sonar-scanner-cli/sonar-scanner-cli-${SONAR_SCANNER_VERSION}-linux-x64.zip" -o /tmp/sonar.zip \
    && unzip -q /tmp/sonar.zip -d /opt \
    && mv "/opt/sonar-scanner-${SONAR_SCANNER_VERSION}-linux-x64" /opt/sonar-scanner \
    && ln -s /opt/sonar-scanner/bin/sonar-scanner /usr/local/bin/sonar-scanner \
    && rm -f /tmp/sonar.zip

ENV GOTOOLCHAIN=local \
    SONAR_SCANNER_HOME=/opt/sonar-scanner \
    PATH="/opt/sonar-scanner/bin:${PATH}"
