# syntax=docker/dockerfile:1
FROM hatchery-eval-base:go1.26

COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/

RUN git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && git add -A \
    && git commit -q -m "Initial tier-b-go-quality-gate-adherence workspace"

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
