# Check Go formatting without modifying files in place.
UNFORMATTED_FILES="$(gofmt -l .)"

if [ -n "$UNFORMATTED_FILES" ]; then
  if [ -n "${GITHUB_ACTIONS:-}" ]; then
    echo '::error::The following files are not properly formatted:'
    while IFS= read -r file; do
      echo "::error::  $file"
    done <<< "$UNFORMATTED_FILES"
  else
    echo 'The following files are not properly formatted:' >&2
    printf '  %s\n' "$UNFORMATTED_FILES" >&2
  fi
  gofmt -d .
  exit 1
fi
