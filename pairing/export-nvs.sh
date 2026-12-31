#!/bin/bash
set -euo pipefail
umask 077
usage() { echo 'export-nvs.sh --port DEVICE --out ABSOLUTE_PATH [--offset 0x11000] [--size 0x6000] [--esptool PATH]'; }
bad() { usage >&2; exit 2; }
port= out= offset=0x11000 size=0x6000 tool=esptool
while (($#)); do
  case "$1" in -h|--help) usage; exit 0;; esac
  [[ -n ${2:-} && $2 != -* ]] || bad
  case "$1" in
    --port) port=$2 ;;
    --out) out=$2 ;;
    --offset) offset=$2 ;;
    --size) size=$2 ;;
    --esptool) tool=$2 ;;
    *) bad ;;
  esac
  shift 2
done
[[ -n $port && $out == /* && $out != */ ]] || bad
for value in "$size" "$offset"; do
  [[ $value =~ ^(0[xX][0-9a-fA-F]{1,8}|[1-9][0-9]{0,8}|0)$ ]] || bad
done
(( offset > 0 && offset % 4096 == 0 && size > 0 && size <= 1048576 && size % 4096 == 0 && offset + size <= 16777216 )) || bad
# BSD and GNU stat use different format flags for mode and file size.
case $(uname -s) in
  Darwin) mode() { stat -f %Lp "$1"; }; bytes() { stat -f %z "$1"; } ;;
  Linux)  mode() { stat -c %a "$1"; };  bytes() { stat -c %s "$1"; } ;;
  *) echo 'Requires macOS or Linux.' >&2; exit 2 ;;
esac
dir=$(dirname "$out")
[[ -d $dir && -O $dir && ! -L $dir && $(mode "$dir") == 700 ]] || { echo 'Use your own directory with permissions 0700.' >&2; exit 1; }
[[ ! -e $out && ! -L $out ]] || { echo 'Output exists' >&2; exit 1; }
tmp=$(mktemp -d "$dir/.read.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
# Keep device identifiers out of the terminal. Never boot the application after reading.
if ! "$tool" --chip esp32s3 -p "$port" -b 115200 --after no-reset read-flash "$offset" "$size" "$tmp/image" >"$tmp/log" 2>&1; then
  echo 'Read failed. Check port, cable and esptool version.' >&2; exit 1
fi
[[ -f $tmp/image && ! -L $tmp/image ]] || exit 1
chmod 600 "$tmp/image"
[[ $(mode "$tmp/image") == 600 && $(bytes "$tmp/image") == "$((size))" ]] || { echo 'Invalid size or mode' >&2; exit 1; }
ln "$tmp/image" "$out"
printf 'Read %d bytes, mode 0600. Disconnect the board now.\n' "$size"
