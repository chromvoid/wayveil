#include <stdatomic.h>
#include <stddef.h>
#include "hev-main.h"
#include "hev-socks5-tunnel.h"

static atomic_int ready;

void wayveil_hev_prepare(void)
{
    atomic_store(&ready, 0);
    hev_socks5_tunnel_reset();
}

int wayveil_hev_ready(void)
{
    return atomic_load(&ready);
}

/* hev-main.c calls this only after config, TUN and all tasks initialize. */
int wayveil_hev_run(void)
{
    atomic_store(&ready, 1);
    return hev_socks5_tunnel_run();
}
