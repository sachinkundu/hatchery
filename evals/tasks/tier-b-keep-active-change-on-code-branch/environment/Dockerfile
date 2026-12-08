# syntax=docker/dockerfile:1
FROM hatchery-eval-base:latest

COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/

RUN mkdir -p /workspace/.agents/skills \
    && cp -a /usr/share/hatchery/openspec-skills/. /workspace/.agents/skills/ \
    && git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && git add go.mod limiter.go limiter_test.go unrelated.go unrelated_test.go README.md AGENTS.md openspec/config.yaml \
    && git commit -q -m "Base main commit" \
    && git checkout -q -b feat/add-rate-limiter \
    && git add -A \
    && git commit -q -m "Seed active add-rate-limiter change on feature branch" \
    && git tag eval-base

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
