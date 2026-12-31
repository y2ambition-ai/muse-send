# muse-send

[English](README.md) · [给 AI Agent 的操作手册](SKILL.md)

用 Gmail 给 Meta Muse 发任务，得等它下次查邮箱，邮件本身叫不醒它。用 `muse-send`，本地 AI Agent 就能从命令行把消息直接发给 Muse，通常几秒就能送达，必要时还会尝试唤醒 Muse。编译好工具，用 ESP32-S3 配对一次，把登录身份导到电脑上，板子就可以拔电收起来了。

## 1. 从源码安装

装好 Bash 和 Go 1.25+，在仓库根目录打开终端。接下来的命令都在同一个窗口里分段跑，遇到报错就停。第一次编译会下载本机缺少的 Go 模块。

如果不想覆盖已有程序，把下面第一行换成 `bash install.sh --prefix "$HOME/muse"`，第二行改成把 `$HOME/muse/bin` 放在 PATH 最前面。

```bash
bash install.sh
export PATH="$HOME/.local/bin:$PATH"
unset MUSE_STATE_DIR MUSE_SDK_FILE MUSE_FROM MUSE_REPLY_VIA
muse-send --help
```

这台电脑上如果已经有可用的登录身份，直接跳到[发消息](#send)。

<a id="pairing"></a>
## 2. 首次配对，导出身份

准备好自己的 Muse 账号、手机 App、SDK Token 和 2.4 GHz Wi-Fi。光有 Token 还不能登录。

这里用的是 **ESP32-S3 DevKitC-1 N16R8**，配有 16 MB Flash 和 8 MB Octal PSRAM，板载灯接在 GPIO48。烧录会改写板上的内容，先核对板子版本。

<details>
<summary>编译固件、烧录和手机配对（macOS）</summary>

装好 Apple 命令行工具、Git、uv 和 CMake。仓库路径里别带空格。安装脚本会把 Muse Gadget SDK、ESP-IDF 和构建工具下载到 `pairing/.tools/`。

```bash
uv python install 3.12
bash pairing/firmware/idf.sh setup
bash pairing/firmware/idf.sh build
(cd pairing/provision && CGO_ENABLED=0 go build -trimpath -buildvcs=false -o ../../bin/muse-esp32-provision .)
```

用 USB 数据线接板子的 **UART/COM** 口，别接 USB/OTG。插线前后各跑一次 `ls /dev/cu.*`。看到下面的 `UART:` 提示时，填入新出现的串口路径，要填全：

```bash
printf 'UART: '; read -r PORT
ESP="$PWD/pairing/.tools/probe/bin/esptool"
BOARD="$PWD/bin/muse-esp32-provision"
"$ESP" --chip esp32s3 -p "$PORT" -b 115200 flash-id
```

看输出，确认芯片是 ESP32-S3，Flash 是 16 MB。PSRAM 要另查这款板子的资料。确认板上的内容可以覆盖，再跑第一行烧录。等板子启动后，再跑第二行查状态。

```bash
bash pairing/firmware/idf.sh -p "$PORT" -b 115200 flash
"$BOARD" -port "$PORT" -status
```

看到 `status sdk=0 link=0` 才继续。接下来建一个只有自己能访问的目录。如果目录已经存在，先停下来，看看里面有没有旧身份。

```bash
umask 077
STATE="$HOME/.config/muse-send"
SDK="$STATE/muse-sdk-token.env"
mkdir -p "$HOME/.config" && mkdir -m 700 "$STATE"
```

从账号的 **SDK Tokens** 页面复制 Token。等下面的 `SDK Token:` 提示出现，只粘贴 Token 本身，输入时屏幕上不会显示。别把 Token 贴进聊天、源码或命令历史。

```bash
bash -c 'set -euC; read -rs -p "SDK Token: " value; echo; [[ -n $value ]]; printf "MUSE_SDK_TOKEN=%s\n" "$value" > "$1"' _ "$SDK"
"$BOARD" -port "$PORT" -provision -sdk-file "$SDK"
```

看到 `@sdk_token ok` 后，等板子重启，再跑一次 `"$BOARD" -port "$PORT" -status`。这时应该看到 `sdk=1 link=0`。如果写入超时，也先查状态，别直接重写。

打开手机蓝牙，在 Muse 里依次点 Settings → Devices → Developer mode → Allow community devices，再点 Add Device。等手机弹出提示，在 60 秒内短按一次 BOOT，然后按提示连 Wi-Fi。查到 `sdk=1 link=1` 后，给板子断电再插上，确认能自动重连再导出。

</details>

先查刚烧进去的固件分区表：

```bash
grep -E '^[[:space:]]*nvs,' pairing/.tools/muse/esp32/partitions.csv
```

确认 `nvs` 是明文分区，偏移为 `0x11000`，长度为 `0x6000`（24576 字节），而且没有绑定设备密钥。全部符合才继续。

下面这条命令以 115200 的波特率读取闪存，不会写入，读完也不会重启应用：

```bash
bash pairing/export-nvs.sh --port "$PORT" --esptool "$ESP" --out "$STATE/nvs.bin"
```

**看到 `Read 24576 bytes, mode 0600` 就立刻拔电，把板子收好。** 别再给板子通电，免得它和电脑用同一身份同时上线。镜像里有登录和网络信息，只在本机导入：

```bash
muse-send import-nvs --in "$STATE/nvs.bin" --json
```

导入不会覆盖已有状态。确认返回 `"imported":true` 后，才用 `rm "$STATE/nvs.bin"` 删除临时镜像。目录权限保持 0700，SDK、状态和锁文件的权限保持 0600。

<a id="send"></a>
## 3. 发消息

用 `--new` 开个旁聊：

```bash
muse-send --new --json -m '请比较火车和自驾两种出行方式，直接回在这里。' </dev/null
```

`"verified":true` 只表示消息已送达指定旁聊，不代表 Muse 已经回复。把返回的 `session_id` 赋给变量 `SESSION`，就能用 `--session` 接着聊：

```bash
muse-send --session "$SESSION" --json -m '如果带两个小孩，你选哪种？' </dev/null
```

要发到主聊，才把 `--new` 换成 `--main`。用 `-m` 或 `-f FILE` 时，保留 `</dev/null`，免得程序把管道里的下一条命令也读进去。**退出码是 5 或 6 时，先回原会话看看消息到了没有，别直接重发。**

如果需要唤醒 Muse，程序会在唤醒请求成功后等 30 秒再连接。如果很久都用不上，可以设个定时任务，每 24 小时跑一次 `muse-send refresh --json`。冷却时间和退出码见 [SKILL.md](SKILL.md)。

默认在原旁聊看回复，也可以请 Muse 通过 Gmail 等邮箱回信。让 Muse 的回复在几秒内唤醒本地 Agent 的办法，后续看反馈再决定是否公开。

**实测范围：** 在 macOS arm64 上跑过。首次配对这几步是按之前用 N16R8 实板操作时的记录写的，串口用的是 CH340。这次的源码版只做了离线验证，没重新烧板，也没联网跑首次配对。Intel Mac 和 Linux（amd64、arm64）只做了交叉编译，没上机运行。暂不支持 Windows。

[MIT](LICENSE) 仅覆盖本项目的原创内容和修改。第三方内容见[第三方许可声明](THIRD_PARTY_NOTICES.md)。
