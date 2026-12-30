# ensure_go_binary verifies that a binary exists in $PATH corresponding to the
# given go-gettable URI. If no such binary exists, it is installed via `go install`.
# Reference: https://github.com/golang/pkgsite/blob/65d33554b34b666d37b22bed7de136b562d5dba8/all.bash#L93-L103
# Copyright 2019 The Go Authors.
ensure_go_bin_path() {
  local gobin
  gobin="$(go env GOBIN)"
  if [ -z "$gobin" ]; then
    gobin="$(go env GOPATH)/bin"
  fi
  case ":$PATH:" in
    *":$gobin:"*) ;;
    *) PATH="$gobin:$PATH"; export PATH ;;
  esac
}

ensure_go_binary() {
  ensure_go_bin_path
  local binary
  binary="$(basename "$1")"
  if ! command -v "$binary" >/dev/null 2>&1; then
    echo "Installing: $1"
    (set -x; go install "$1@latest")
  fi
}
