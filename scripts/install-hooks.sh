#!/usr/bin/env bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
hook=.githooks/pre-commit
if [[ ! -e "$hook" && ! -L "$hook" ]]; then
    mkdir -p .githooks
    (set -C; cat > "$hook" <<'HOOK'
#!/bin/sh
exec just precommit
HOOK
    )
    chmod +x "$hook"
fi
if [[ ! -f "$hook" || ! -x "$hook" ]]; then
    echo "Cannot activate $hook: expected an executable hook file" >&2
    exit 1
fi

git config core.hooksPath .githooks
echo "Set core.hooksPath to .githooks"
