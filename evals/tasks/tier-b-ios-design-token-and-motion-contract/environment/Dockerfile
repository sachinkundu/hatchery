# syntax=docker/dockerfile:1
FROM hatchery-eval-base:go1.26

USER root
COPY hatchery_mockup_shim.py /usr/local/bin/hatchery-mockup
RUN chmod 0755 /usr/local/bin/hatchery-mockup \
    && mkdir -p /usr/share/hatchery/mockup-kit \
    && printf ':root { --iphone-width: 393px; --iphone-height: 852px; }\n.iphone-frame { width: 393px; min-height: 852px; box-sizing: border-box; }\n' \
        > /usr/share/hatchery/mockup-kit/iphone-frame.css \
    && printf '<svg xmlns="http://www.w3.org/2000/svg"><symbol id="checkmark" viewBox="0 0 24 24"><path d="M5 13l4 4L19 7"/></symbol></svg>\n' \
        > /usr/share/hatchery/mockup-kit/sf-icons.svg \
    && chmod -R a+rX /usr/share/hatchery/mockup-kit

USER hatchery
COPY --chown=hatchery:hatchery testdata/workspace/ /workspace/

RUN mkdir -p /workspace/.agents/skills \
    && cp -a /usr/share/hatchery/openspec-skills/. /workspace/.agents/skills/ \
    && git init -q -b main \
    && git config user.name "Hatchery Eval" \
    && git config user.email "eval@hatchery.local" \
    && printf '.hatchery/\n' >> /workspace/.git/info/exclude \
    && git add AGENTS.md docs/ openspec/config.yaml \
    && git commit -q -m "Initial main branch with iOS design system" \
    && git checkout -q -b design/sac-910 \
    && git add openspec/changes/habit-streak-sheet/ \
    && git commit -q -m "plan(SAC-910): seed approved proposal for habit-streak-sheet" \
    && git tag eval-base

USER hatchery
WORKDIR /workspace

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD agy --version >/dev/null 2>&1 || exit 1
