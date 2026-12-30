#!/usr/bin/env bash
set -euo pipefail

# Static analysis and syntax checks (used locally and in CI).
cd "$(dirname "$0")/.."

# shellcheck source=scripts/ci-lint-install.sh
source scripts/ci-lint-install.sh
# shellcheck source=scripts/ci-lint-fmt.sh
source scripts/ci-lint-fmt.sh

(
  set -x
  go vet ./...
  staticcheck ./...
)

for f in internal/webui/static/*.js; do
  if [ "$(basename "$f")" = "open.js" ]; then
    node --input-type=commonjs --check < "$f"
  else
    node --input-type=module --check < "$f"
  fi
done
