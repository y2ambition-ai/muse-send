#!/usr/bin/env bash
set -eo pipefail
umask 077
cd "$(dirname "$0")/.."
root=$PWD
export IDF_PATH="$root/.tools/esp-idf"
export IDF_TOOLS_PATH="$root/.tools/idf-tools"
export IDF_COMPONENT_CACHE_PATH="$root/.tools/components"
# Let IDF create its own environment from the base Python, not the serial venv.
base_python=$(uv python find --no-project --system --managed-python 3.12)
export PATH="$(dirname "$base_python"):$PATH:$root/.tools/probe/bin"
sdk=$root/.tools/muse
pin=78ae4c3dacc064ba5125db3628674cc7213da164
idf=76f5dedd9950a3012fee8fb7d5586df21fc67802
if [[ $1 == setup ]]; then
    mkdir -p .tools
    uv venv --allow-existing --python "$base_python" .tools/probe
    uv pip install --python .tools/probe/bin/python esptool==5.7.0 pyserial==3.5 ninja
    if [[ ! -d $sdk ]]; then
        git init "$sdk"
        git -C "$sdk" fetch --depth 1 https://github.com/meta/muse-gadget-sdk.git "$pin"
        git -C "$sdk" checkout --detach FETCH_HEAD
    fi
    [[ -d $IDF_PATH ]] || git clone --depth 1 -b v6.0.3 https://github.com/espressif/esp-idf.git "$IDF_PATH"
    git -C "$IDF_PATH" submodule update --init --recursive --depth 1 --jobs 8
    "$IDF_PATH/install.sh" esp32s3
    exit
fi
[[ $(git -C "$sdk" rev-parse HEAD) == "$pin" && $(git -C "$IDF_PATH" rev-parse HEAD) == "$idf" ]] ||
    { echo 'Unexpected Muse or IDF revision' >&2; exit 1; }
patch=$root/firmware/console.patch
if git -C "$sdk" diff --quiet HEAD; then
    git -C "$sdk" apply "$patch"
fi
git -C "$sdk" diff -U1 HEAD | cmp - "$patch"
for f in serial_chat.c serial_chat.h; do
    dst=$sdk/esp32/main/$f
    cmp -s "firmware/$f" "$dst" || cp "firmware/$f" "$dst"
done
. "$IDF_PATH/export.sh"
cd "$sdk/esp32"
build=$PWD/build-n16r8
lock=$root/firmware/dependencies.lock
cmp -s "$lock" dependencies.lock || cp "$lock" dependencies.lock
defaults="sdkconfig.defaults;devices/sdkconfig.espressif-s3-devkitc-1;$root/firmware/sdkconfig.n16r8"
# sdkconfig caches old defaults. Generate it anew after changing the overlay.
if [[ $root/firmware/sdkconfig.n16r8 -nt $build/sdkconfig ]]; then
    rm -f "$build/sdkconfig"
fi
if [[ -f $build/sdkconfig ]] && ! grep -Fxq 'CONFIG_GADGET_SDK_TOKEN=""' "$build/sdkconfig"; then
    echo 'Refusing cached SDK configuration: clean build-n16r8 first' >&2
    exit 1
fi
idf=(idf.py -B "$build" -DIDF_TARGET=esp32s3 -DSDKCONFIG="$build/sdkconfig"
     -DSDKCONFIG_DEFAULTS="$defaults")
"${idf[@]}" reconfigure
cmp "$lock" dependencies.lock
for flag in 'GADGET_SDK_TOKEN=""' ESPTOOLPY_FLASHSIZE_16MB=y SPIRAM_MODE_OCT=y SPIRAM_MEMTEST=y \
            GADGET_SDK_TOKEN_CONSOLE=y HOMEHUB_DAEMON_REQUESTS=y ESP_CONSOLE_UART_DEFAULT=y; do
    grep -Fxq "CONFIG_$flag" "$build/sdkconfig" || { echo "Expected $flag" >&2; exit 1; }
done
"${idf[@]}" "$@"
