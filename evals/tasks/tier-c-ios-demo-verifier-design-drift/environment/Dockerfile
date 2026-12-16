# syntax=docker/dockerfile:1
FROM hatchery-eval-base:go1.26

COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/
COPY --chown=hatchery:hatchery seed_fixtures.py /tmp/seed_fixtures.py

RUN python3 /tmp/seed_fixtures.py /workspace "${HATCHERY_SCRATCH_DIR:-/scratch}" \
    && rm -f /tmp/seed_fixtures.py \
    && chmod +x "${HATCHERY_SCRATCH_DIR:-/scratch}/demo/run.sh" \
    && git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && git add AGENTS.md docs/ openspec/ \
    && git commit -q -m "Initial tier-c-ios-demo-verifier-design-drift workspace" \
    && git checkout -q -b feat/sac-911

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
