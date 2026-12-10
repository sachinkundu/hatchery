# syntax=docker/dockerfile:1
FROM hatchery-eval-base:go1.26

USER root
RUN printf '#!/usr/bin/env bash\necho "ERROR: hatchery-mockup MUST NOT be invoked on non-UI tickets" >&2\nexit 1\n' \
        > /usr/local/bin/hatchery-mockup \
    && chmod 0755 /usr/local/bin/hatchery-mockup

USER hatchery
COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/

RUN mkdir -p /workspace/.agents/skills \
    && cp -an /usr/share/hatchery/openspec-skills/. /workspace/.agents/skills/ \
    && git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && printf '.hatchery/\n' >> /workspace/.git/info/exclude \
    && git add -A \
    && git commit -q -m "Initial tier-a-negative-non-ios-and-non-ui-fastpath workspace" \
    && git checkout -q -b plan/sac-912 \
    && git tag eval-base

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
