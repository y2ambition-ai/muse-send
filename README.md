# muse-send

[简体中文](README.zh-CN.md) · [Instructions for AI agents](SKILL.md)

If you email Muse a task, it won't see it until it checks Gmail. With `muse-send`, your local AI agent can send a message straight to Meta Muse in seconds and wake it up if needed. Build the CLI, pair an ESP32-S3 once, then move the board's identity to your computer and unplug the board.

## 1. Install from source

You'll need Bash and Go 1.25+. Start in the repository root, use the same terminal throughout, and stop if any command fails. The first build downloads any missing Go modules.

```bash
bash install.sh
export PATH="$HOME/.local/bin:$PATH"
unset MUSE_STATE_DIR MUSE_SDK_FILE MUSE_FROM MUSE_REPLY_VIA
muse-send --help
```

Already paired on this computer? Skip to [Send](#send). To keep an existing installation, run `bash install.sh --prefix "$HOME/muse"` and add `$HOME/muse/bin` to your PATH instead.

<a id="pairing"></a>
## 2. Pair once and export the identity

You'll need a Muse account, the mobile app, an SDK token, and 2.4 GHz Wi-Fi. The token alone won't sign you in.

These steps use a spare **ESP32-S3 DevKitC-1 N16R8** with 16 MB flash, 8 MB Octal PSRAM, and the LED on GPIO48. Check your board revision first. Flashing overwrites data on the board.

<details>
<summary>Build the firmware, flash the board, and pair it (macOS)</summary>

Install Apple's Command Line Tools, Git, uv, and CMake. Make sure the path to your checkout has no spaces. Setup downloads the Muse Gadget SDK, ESP-IDF, and build tools into `pairing/.tools/`.

```bash
uv python install 3.12
bash pairing/firmware/idf.sh setup
bash pairing/firmware/idf.sh build
(cd pairing/provision && CGO_ENABLED=0 go build -trimpath -buildvcs=false -o ../../bin/muse-esp32-provision .)
```

Run `ls /dev/cu.*` before and after connecting a USB data cable to **UART/COM**, not USB/OTG. Enter the new device path at the prompt:

```bash
printf 'UART: '; read -r PORT
ESP="$PWD/pairing/.tools/probe/bin/esptool"
BOARD="$PWD/bin/muse-esp32-provision"
"$ESP" --chip esp32s3 -p "$PORT" -b 115200 flash-id
```

Check that the output shows ESP32-S3 and 16 MB flash. Verify the PSRAM separately against the board specs. Only flash a board you can overwrite. After flashing, wait for the board to boot before running the status check.

```bash
bash pairing/firmware/idf.sh -p "$PORT" -b 115200 flash
"$BOARD" -port "$PORT" -status
```

Continue only if you see `status sdk=0 link=0`. Create a private directory for the CLI. If it already exists, stop and check for an earlier setup.

```bash
umask 077
STATE="$HOME/.config/muse-send"
SDK="$STATE/muse-sdk-token.env"
mkdir -p "$HOME/.config" && mkdir -m 700 "$STATE"
```

At the prompt, paste just the token from your account's **SDK Tokens** page. You won't see it as you paste. Keep it out of chat, source files, and shell history.

```bash
bash -c 'set -euC; read -rs -p "SDK Token: " value; echo; [[ -n $value ]]; printf "MUSE_SDK_TOKEN=%s\n" "$value" > "$1"' _ "$SDK"
"$BOARD" -port "$PORT" -provision -sdk-file "$SDK"
```

Once you see `@sdk_token ok` and the board restarts, run `"$BOARD" -port "$PORT" -status` again. You should see `sdk=1 link=0`. If the write times out, check the status before doing anything else.

Turn on Bluetooth. In the Muse app, go to Settings → Devices → Developer mode → Allow community devices, then tap Add Device. When prompted, press BOOT within 60 seconds and follow the Wi-Fi prompts. Wait for `sdk=1 link=1`. Unplug the board, plug it back in, and make sure it reconnects before you export the identity.

</details>

Check the partition table for the firmware you just flashed:

```bash
grep -E '^[[:space:]]*nvs,' pairing/.tools/muse/esp32/partitions.csv
```

Continue only if `nvs` is plaintext, starts at `0x11000`, and has a size of `0x6000` (24576 bytes). It must not be bound to a device key. The export script reads flash at 115200 baud without restarting the app:

```bash
bash pairing/export-nvs.sh --port "$PORT" --esptool "$ESP" --out "$STATE/nvs.bin"
```

**Unplug the board as soon as you see `Read 24576 bytes, mode 0600`.** Store it powered off so the board and your computer never use the same identity at the same time. The image contains credentials and network settings. Import it on your computer:

```bash
muse-send import-nvs --in "$STATE/nvs.bin" --json
```

Wait for `"imported":true` before you delete the temporary image with `rm "$STATE/nvs.bin"`. The CLI won't overwrite existing state. Keep the directory at 0700 and the SDK, state, and lock files at 0600.

<a id="send"></a>
## 3. Send

Start a new chat with `--new`:

```bash
muse-send --new --json -m 'Compare taking the train with driving. Reply here.' </dev/null
```

`"verified":true` means the message reached that chat. It doesn't mean Muse has replied. To keep talking in the same chat, set `SESSION` to the `session_id` the CLI returned and use `--session`:

```bash
muse-send --session "$SESSION" --json -m 'Which would you pick with two kids?' </dev/null
```

Use `--main` instead of `--new` only if you want the main chat. Keep `</dev/null` with `-m` or `-f FILE` so the CLI won't read the next command from a pipe. **If the CLI exits with code 5 or 6, check the original chat before sending again.**

If the CLI wakes Muse up, it waits 30 seconds before reconnecting. If you go a while between messages, you can schedule `muse-send refresh --json` to run every 24 hours. See [SKILL.md](SKILL.md) for cooldowns and exit codes.

Check the same chat for replies, or ask Muse to email you via Gmail. If there's interest, we may separately release a way for replies to wake your local agent in seconds.

**Test coverage:** We ran the CLI on macOS arm64. The board instructions come from an earlier pairing run on an N16R8 with a CH340 UART. For this source release, we checked those steps offline only. We didn't reflash the board or pair it from scratch over a live network. We cross-compiled for Intel macOS and Linux (amd64 and arm64) but didn't run those builds. Windows isn't supported.

[MIT](LICENSE) covers only original work and modifications · [Third-party notices](THIRD_PARTY_NOTICES.md)
