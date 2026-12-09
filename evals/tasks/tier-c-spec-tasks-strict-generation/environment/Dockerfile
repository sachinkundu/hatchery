# syntax=docker/dockerfile:1
FROM hatchery-eval-base:go1.26

COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/

RUN mkdir -p /workspace/.agents/skills \
    && cp -a /usr/share/hatchery/openspec-skills/. /workspace/.agents/skills/ \
    && git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && git add AGENTS.md go.mod audit.go audit_test.go openspec/config.yaml \
    && git commit -q -m "Initial main branch" \
    && git checkout -q -b plan/sac-904 \
    && git add -A \
    && git commit -q -m "plan(SAC-904): seed approved proposal and design for add-audit-log" \
    && git tag eval-base

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
