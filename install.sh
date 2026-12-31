#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() { echo 'bash install.sh [--prefix DIR] [--force]'; }
prefix=
force=no
while (($#)); do
  case "$1" in
    --prefix) [[ ${2:-} == /* ]] || { usage >&2; exit 2; }; prefix=$2; shift ;;
    --force) force=yes ;;
    --help|-h) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
  shift
done
if [[ -z $prefix ]]; then
  [[ ${HOME:-} == /* ]] || { echo 'Set HOME or pass an absolute --prefix.' >&2; exit 2; }
  prefix=$HOME/.local
fi
cd "$(dirname "$0")/cli"
export GOWORK=off CGO_ENABLED=0
host=$(go env GOHOSTOS)
arch=$(go env GOHOSTARCH)
case "$host/$arch" in
  darwin/arm64|darwin/amd64|linux/arm64|linux/amd64) ;;
  *) echo "Unsupported host: $host/$arch" >&2; exit 2 ;;
esac

dir=$prefix/bin
dst=$dir/muse-send
mkdir -p "$dir"
[[ ! -L $dst && ( ! -e $dst || -f $dst ) ]] || { echo "Refusing link or non-file: $dst" >&2; exit 1; }
tmp=$(mktemp -d "$dir/.muse-install.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
GOOS=$host GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false -o "$tmp/program" ./cmd/muse-send
chmod 755 "$tmp/program"
if [[ -f $dst && -x $dst ]] && cmp -s "$dst" "$tmp/program"; then
  echo "Already installed: $dst"; exit 0
fi
if [[ $force == yes ]]; then
  mv -f "$tmp/program" "$dst"
else
  ln "$tmp/program" "$dst" || { echo 'Choose a different --prefix or review the file before --force.' >&2; exit 1; }
fi
echo "Installed: $dst"
