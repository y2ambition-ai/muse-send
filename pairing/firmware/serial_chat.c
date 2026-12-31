// The wired console reports pairing status only. Token provisioning stays
// with the SDK's separate sdk_token_console_command handler.
#include "serial_chat.h"
#include "sdkconfig.h"
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include "identity.h"
#include "noise_control.h"

#if !CONFIG_ESP_CONSOLE_UART || !CONFIG_ESP_CONSOLE_SECONDARY_NONE || CONFIG_MUSE_ENABLED
#error "serial_chat requires a single UART console and Link-only firmware"
#endif

bool serial_chat_command(const char *line)
{
    if (strncmp(line, "muse ", 5)) return false;
    const char *rid = line + 5;
    if (strspn(rid, "0123456789abcdef") != 16 || rid[16] != ' ') return true;
    if (!strcmp(rid + 17, "status")) {
        printf("@muse %.16s status sdk=%d link=%d\n", rid, identity_sdk_token() != NULL,
               noise_ctrl_session_live() != 0);
    } else {
        printf("@muse %.16s error unsupported\n", rid);
    }
    fflush(stdout);
    return true;
}
