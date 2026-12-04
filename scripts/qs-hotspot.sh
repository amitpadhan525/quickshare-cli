#!/usr/bin/env bash
#
# qs-hotspot.sh - concurrent AP+STA Wi-Fi hotspot helper for QuickShare.
#
# This script is the ONLY privileged component. The QuickShare CLI invokes it
# via pkexec (polkit) for the start/stop actions; the CLI itself never runs as
# root. It mirrors the verified logic from scripts/qs-doctor.sh (check.sh):
#   * a dedicated virtual AP interface (`ap0`) on the SAME channel as the
#     upstream Wi-Fi client, so internet stays up while the hotspot runs,
#   * hostapd (WPA2-PSK) on ap0, dnsmasq (port=0, DHCP-only) on ap0,
#   * ap0 left unmanaged by NetworkManager (the STA stays under NM),
#   * firewall opened for ap0 + the transfer port, closed on teardown.
#
# Subcommands:
#   qs-hotspot [--state DIR] detect
#       Print KEY=VALUE environment facts (non-privileged read ops). Used by
#       `quickshare doctor` and to decide whether concurrent mode is possible.
#   qs-hotspot [--state DIR] start <sta> <port>
#       Bring up the concurrent hotspot beside <sta>. Prints KEY=VALUE result
#       (SSID, password, gateway, ap_iface, channel, port, mode) on success.
#       Exits non-zero if concurrent mode is impossible (driver lacks
#       managed+AP, upstream channel is DFS 52-144, hostapd/dnsmasq fail, or
#       the STA loses its connection/internet), so the caller can fall back to
#       the existing exclusive (NM) hotspot mode.
#   qs-hotspot [--state DIR] stop
#       Tear down a previously started hotspot (kill hostapd/dnsmasq, delete
#       ap0, close firewall rules). Best-effort; safe to call repeatedly.
#
# Nothing machine-specific is hardcoded: interface, channel, band, width,
# subnet, SSID, password and country code are all detected or derived at
# runtime.
set -u

STATE_DIR="${QS_HOTSPOT_STATE:-/tmp/qs-hotspot}"
AP=ap0
NM_CONF_DIR="/etc/NetworkManager/conf.d"
NM_CONF="$NM_CONF_DIR/99-quickshare-ap.conf"

usage() {
    echo "usage: qs-hotspot [--state DIR] {detect|start <sta> <port>|stop}" >&2
    exit 2
}

# Parse a leading --state DIR option if present.
if [ "${1:-}" = "--state" ]; then
    STATE_DIR="${2:-}"
    shift 2 || usage
fi
[ -n "${STATE_DIR:-}" ] || STATE_DIR=/tmp/qs-hotspot

cmd="${1:-}"
[ -n "$cmd" ] || usage

log() { echo "[qs-hotspot] $*" >&2; }
err() { echo "[qs-hotspot] ERROR: $*" >&2; exit 1; }

have() { command -v "$1" >/dev/null 2>&1; }

# -----------------------------------------------------------------------------
# Environment facts (detect) — read-only, does not require root.
# -----------------------------------------------------------------------------
cmd_detect() {
    local sta phy drv cc freq width cent channel band gw lanip combo concurrent dfs
    local uptime_wifi="no"

    sta="$(nmcli -t -f DEVICE,TYPE,STATE device 2>/dev/null \
        | awk -F: '$2=="wifi"&&$3=="connected"{print $1;exit}')"
    if [ -z "$sta" ]; then
        sta="$(iw dev 2>/dev/null | awk -v ap="$AP" '$1=="Interface"&&$2!=ap{print $2;exit}')"
    fi
    [ -n "$sta" ] || err "no Wi-Fi interface found"

    phy="$(iw dev "$sta" info 2>/dev/null | awk '/wiphy/{print $2}')"
    phy="phy${phy#phy}"
    drv="$(basename "$(readlink -f /sys/class/net/$sta/device/driver 2>/dev/null)" 2>/dev/null)"
    [ -n "$drv" ] || drv="unknown"

    cc="$(iw reg get 2>/dev/null | awk '/^country/{gsub(":","",$2); print $2; exit}')"
    [ "$cc" = "00" ] && cc=""

    freq=""; width=""; cent=""; channel=""; band=""
    if iw dev "$sta" link 2>/dev/null | grep -q Connected; then
        uptime_wifi="yes"
        freq="$(iw dev "$sta" link 2>/dev/null | awk '/freq:/{print int($2)}')"
        info="$(iw dev "$sta" info 2>/dev/null)"
        width="$(grep -o 'width: [0-9]*' <<<"$info" | awk '{print $2}')"
        width=${width:-20}
        cent="$(grep -o 'center1: [0-9]*' <<<"$info" | awk '{print $2}')"
        if [ -n "$freq" ]; then
            if [ "$freq" -ge 5000 ]; then band=5; channel=$(((freq-5000)/5)); else band=2.4; channel=$(((freq-2407)/5)); [ "$freq" = 2484 ] && channel=14; fi
        fi
    fi

    gw="$(ip route show default dev "$sta" 2>/dev/null | awk '{print $3;exit}')"
    lanip="$(ip -4 -o addr show dev "$sta" 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -1)"

    concurrent="no"
    combo="$(iw phy "$phy" info 2>/dev/null | sed -n '/valid interface combinations/,/HT Capability overrides\|Device supports/p' | sed '$d' | tr '\n' ' ')"
    if echo "$combo" | grep -qE 'managed.*AP|AP.*managed'; then
        concurrent="yes"
    fi

    dfs="no"
    if [ "$band" = 5 ] && [ -n "$channel" ] && [ "$channel" -ge 52 ] && [ "$channel" -le 144 ]; then
        dfs="yes"
    fi

    cat <<EOF
sta_iface=$sta
phy=$phy
driver=$drv
country=$cc
freq_mhz=$freq
channel=$channel
band=$band
width_mhz=$width
center1=$cent
gateway=$gw
lan_ip=$lanip
concurrent=$concurrent
dfs=$dfs
wifi_connected=$uptime_wifi
EOF
}

# -----------------------------------------------------------------------------
# Pick a free 192.168.x.0/24 subnet by inspecting addresses and routes.
# -----------------------------------------------------------------------------
pick_subnet() {
    local n
    for n in 12 37 58 77 113 151 203; do
        if ! { ip -4 addr; ip -4 route; } 2>/dev/null | grep -q "192\.168\.$n\."; then
            echo "192.168.$n"; return 0
        fi
    done
    return 1
}

# -----------------------------------------------------------------------------
# Firewall helpers (opened on start, closed on stop).
# -----------------------------------------------------------------------------
fw_active="none"

fw_detect() {
    if have ufw && ufw status 2>/dev/null | grep -q 'Status: active'; then fw_active="ufw"
    elif systemctl is-active -q firewalld 2>/dev/null; then fw_active="firewalld"
    elif nft list ruleset 2>/dev/null | grep -q 'hook input'; then fw_active="nft"; fi
}

fw_open() {
    local port="$1"
    fw_detect
    case "$fw_active" in
        ufw)
            ufw allow in on "$AP" >/dev/null 2>&1 || log "ufw: could not allow in on $AP"
            ufw allow "$port/tcp" >/dev/null 2>&1 || log "ufw: could not allow $port/tcp"
            ;;
        firewalld)
            firewall-cmd -q --zone=trusted --add-interface="$AP" >/dev/null 2>&1 \
                || log "firewalld: could not add $AP to trusted zone"
            firewall-cmd -q --add-port="$port/tcp" >/dev/null 2>&1 \
                || log "firewalld: could not add $port/tcp"
            ;;
        nft)
            log "WARN: raw nftables rules detected; allow input on $AP and TCP $port manually"
            ;;
        *)
            log "WARN: no firewall detected; hotspot traffic may be blocked by the host firewall"
            ;;
    esac
}

fw_close() {
    local port="$1"
    case "$fw_active" in
        ufw)
            ufw delete allow in on "$AP" >/dev/null 2>&1
            ufw delete allow "$port/tcp" >/dev/null 2>&1
            ;;
        firewalld)
            firewall-cmd -q --zone=trusted --remove-interface="$AP" >/dev/null 2>&1
            firewall-cmd -q --remove-port="$port/tcp" >/dev/null 2>&1
            ;;
    esac
}

# -----------------------------------------------------------------------------
# Write a hostapd config that matches the upstream channel/width.
# Tries HT40/VHT80 first; the caller retries with plain 20 MHz on failure.
# -----------------------------------------------------------------------------
write_hostapd_conf() {
    local sta="$1" channel="$2" band="$3" width="$4" cent="$5" ssid="$6" pass="$7" cc="$8"
    local hw_mode ht_conf vht_conf=""
    if [ "$band" = 5 ]; then hw_mode="a"; else hw_mode="g"; fi

    {
        echo "interface=$AP"
        echo "driver=nl80211"
        echo "ssid=$ssid"
        if [ -n "$cc" ]; then
            echo "country_code=$cc"
            echo "ieee80211d=1"
        fi
        echo "hw_mode=$hw_mode"
        echo "channel=$channel"
        echo "ieee80211n=1"
        echo "wmm_enabled=1"
        if [ "$width" -ge 40 ]; then
            if [ "$band" = 5 ]; then
                local b=36
                [ "$channel" -ge 149 ] && b=149
                local s="+"
                [ $(( ((channel-b)/4) % 2 )) -ne 0 ] && s="-"
                ht_conf="[HT40$s][SHORT-GI-20][SHORT-GI-40]"
            else
                # 2.4 GHz: secondary-channel offset from center1 vs primary frequency.
                local pri=$((2407 + channel*5))
                local s="+"
                [ -n "$cent" ] && [ "$cent" -le "$pri" ] && s="-"
                ht_conf="[HT40$s][SHORT-GI-20][SHORT-GI-40]"
            fi
            echo "ht_capab=$ht_conf"
            if [ "$band" = 5 ] && [ "$width" -ge 80 ] && [ -n "$cent" ]; then
                echo "ieee80211ac=1"
                echo "vht_oper_chwidth=$([ "$width" -ge 160 ] && echo 2 || echo 1)"
                echo "vht_oper_centr_freq_seg0_idx=$(((cent-5000)/5))"
            fi
        else
            echo "ht_capab=[SHORT-GI-20]"
        fi
        echo "wpa=2"
        echo "wpa_passphrase=$pass"
        echo "wpa_key_mgmt=WPA-PSK"
        echo "rsn_pairwise=CCMP"
    } > "$STATE_DIR/hostapd.conf"
}

# -----------------------------------------------------------------------------
# Derive a locally-administered MAC for ap0 from the STA MAC.
# -----------------------------------------------------------------------------
derive_ap_mac() {
    local sta="$1"
    local mac b c d e f
    mac="$(cat /sys/class/net/$sta/address 2>/dev/null)" || return 1
    IFS=: read -r a b c d e f <<<"$mac" || return 1
    # Set the locally-administered bit (0x02) on the first octet, bump the last.
    printf '%02x:%s:%s:%s:%s:%02x' \
        "$((0x$a | 2))" "$b" "$c" "$d" "$e" "$(((0x$f + 1) & 255))"
}

# -----------------------------------------------------------------------------
# start: bring up the concurrent AP+STA hotspot.
# -----------------------------------------------------------------------------
cmd_start() {
    local sta="$1" port="$2"
    [ -n "$sta" ] || err "start: missing STA interface"
    [ -n "$port" ] || err "start: missing port"

    mkdir -p "$STATE_DIR"
    pkill -f 'qs-hostapd.conf|qs-dnsmasq.conf' 2>/dev/null || true
    iw dev "$AP" del 2>/dev/null || true

    # Driver must support managed + AP simultaneously on one channel.
    local phy combo concurrent
    phy="$(iw dev "$sta" info 2>/dev/null | awk '/wiphy/{print $2}')"
    phy="phy${phy#phy}"
    combo="$(iw phy "$phy" info 2>/dev/null \
        | sed -n '/valid interface combinations/,/HT Capability overrides\|Device supports/p' | sed '$d' | tr '\n' ' ')"
    if ! echo "$combo" | grep -qE 'managed.*AP|AP.*managed'; then
        err "driver does not support concurrent managed+AP (valid interface combinations: $combo)"
    fi

    # Upstream must be connected and not on a DFS channel (52-144 on 5 GHz).
    local link freq channel band cc width cent
    link="$(iw dev "$sta" link 2>/dev/null)"
    grep -q Connected <<<"$link" || err "$sta is not connected to Wi-Fi; connect first"
    freq="$(awk '/freq:/{print int($2)}' <<<"$link")"
    [ "$freq" -ge 5925 ] && err "6 GHz upstream not supported; connect to 2.4/5 GHz"
    info="$(iw dev "$sta" info 2>/dev/null)"
    width="$(grep -o 'width: [0-9]*' <<<"$info" | awk '{print $2}')"
    width=${width:-20}
    cent="$(grep -o 'center1: [0-9]*' <<<"$info" | awk '{print $2}')"
    if [ "$freq" -ge 5000 ]; then band=5; channel=$(((freq-5000)/5)); else band=2.4; channel=$(((freq-2407)/5)); [ "$freq" = 2484 ] && channel=14; fi
    cc="$(iw reg get 2>/dev/null | awk '/^country/{gsub(":","",$2); print $2; exit}')"
    [ "$cc" = "00" ] && cc=""
    if [ "$band" = 5 ] && [ "$channel" -ge 52 ] && [ "$channel" -le 144 ]; then
        err "upstream channel $channel is DFS (52-144); concurrent AP refused (use exclusive mode or a non-DFS upstream channel)"
    fi

    local gw subnet ip ssid pass ap_mac
    gw="$(ip route show default dev "$sta" 2>/dev/null | awk '{print $3;exit}')"
    gw="${gw:-1.1.1.1}"
    subnet="$(pick_subnet)" || err "no free 192.168.x.0/24 subnet found"
    ip="$subnet.1"
    ssid="QS-$(od -An -N2 -tx1 /dev/urandom | tr -d ' \n')"
    pass="$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 12)"

    # Keep ap0 unmanaged by NM; leave the STA under NM.
    if [ ! -f "$NM_CONF" ] || ! grep -qs "interface-name:$AP" "$NM_CONF"; then
        mkdir -p "$NM_CONF_DIR"
        printf '[keyfile]\nunmanaged-devices=interface-name:%s\n' "$AP" > "$NM_CONF"
        nmcli device set "$AP" managed no 2>/dev/null || true
        systemctl reload NetworkManager 2>/dev/null || true
        sleep 1
    fi
    nmcli device set "$AP" managed no 2>/dev/null || true

    ap_mac="$(derive_ap_mac "$sta")" || err "could not read STA MAC"

    # Try matching width first (HT40/VHT80), then fall back to plain 20 MHz.
    local okap=0 attempt
    for attempt in match plain; do
        pkill -f 'qs-hostapd.conf|qs-dnsmasq.conf' 2>/dev/null || true
        iw dev "$AP" del 2>/dev/null || true
        iw dev "$sta" interface add "$AP" type __ap >/dev/null 2>&1 \
            || { err "driver refused to create virtual AP interface $AP"; }
        [ -n "$ap_mac" ] && ip link set "$AP" address "$ap_mac" >/dev/null 2>&1 || true
        ip addr add "$ip/24" dev "$AP" >/dev/null 2>&1
        ip link set "$AP" up >/dev/null 2>&1 || err "could not bring $AP up"

        local w="$width"
        [ "$attempt" = "plain" ] && w=20
        write_hostapd_conf "$sta" "$channel" "$band" "$w" "$cent" "$ssid" "$pass" "$cc"

        if hostapd -B -P "$STATE_DIR/hostapd.pid" "$STATE_DIR/hostapd.conf" \
               >"$STATE_DIR/hostapd.out" 2>&1 \
           && sleep 1 && kill -0 "$(cat "$STATE_DIR/hostapd.pid" 2>/dev/null)" 2>/dev/null; then
            okap=1
            break
        else
            log "hostapd failed ($attempt config, ch $channel, ${w} MHz):"
            tail -5 "$STATE_DIR/hostapd.out" 2>/dev/null | sed 's/^/           /' >&2
            iw dev "$AP" del 2>/dev/null || true
        fi
    done
    [ "$okap" = 1 ] || err "hostapd could not start beside $sta"

    # Verify ap0 landed on the same channel.
    local apch
    apch="$(iw dev "$AP" info 2>/dev/null | awk '/channel/{print $2;exit}')"
    [ "$apch" = "$channel" ] || err "hotspot channel $apch != upstream channel $channel"

    # dnsmasq: port=0 (no DNS/DHCP server ports), DHCP-only on ap0.
    # dnsmasq daemonizes by default, so verify via its pid-file, not $!.
    cat > "$STATE_DIR/dnsmasq.conf" <<EOF
interface=$AP
bind-interfaces
port=0
dhcp-authoritative
dhcp-range=$subnet.10,$subnet.100,12h
dhcp-leasefile=$STATE_DIR/leases
EOF
    dnsmasq -C "$STATE_DIR/dnsmasq.conf" --pid-file="$STATE_DIR/dnsmasq.pid" \
        >"$STATE_DIR/dnsmasq.out" 2>&1
    local dnsmasq_rc=$?
    sleep 1
    local dnsmasq_pid
    dnsmasq_pid="$(cat "$STATE_DIR/dnsmasq.pid" 2>/dev/null)"
    if [ $dnsmasq_rc -ne 0 ] || [ -z "$dnsmasq_pid" ] || ! kill -0 "$dnsmasq_pid" 2>/dev/null; then
        log "dnsmasq failed to start (rc=$dnsmasq_rc):"
        cat "$STATE_DIR/dnsmasq.out" >&2 2>/dev/null
        err "dnsmasq could not start on $AP"
    fi

    fw_open "$port"

    # Post-start verification: STA still connected, internet still reachable.
    if ! iw dev "$sta" link 2>/dev/null | grep -q Connected; then
        err "$sta lost its Wi-Fi connection after hotspot start"
    fi
    if ! ping -c2 -W2 -I "$sta" "$gw" >/dev/null 2>&1; then
        err "internet not reachable via $sta after hotspot start"
    fi

    cat <<EOF
mode=concurrent
ap_iface=$AP
sta_iface=$sta
ssid=$ssid
password=$pass
gateway=$ip
channel=$channel
band=$band
width_mhz=$width
port=$port
subnet=$subnet
fw=$fw_active
EOF
}

# -----------------------------------------------------------------------------
# stop: tear down a previously started concurrent hotspot.
# -----------------------------------------------------------------------------
cmd_stop() {
    local port="${2:-45333}"
    # Kill the processes we started (pid-files are the source of truth).
    for f in hostapd dnsmasq; do
        if [ -f "$STATE_DIR/$f.pid" ]; then
            kill "$(cat "$STATE_DIR/$f.pid" 2>/dev/null)" 2>/dev/null || true
            rm -f "$STATE_DIR/$f.pid"
        fi
    done
    pkill -f "hostapd -B -P $STATE_DIR/hostapd.pid $STATE_DIR/hostapd.conf" 2>/dev/null || true
    pkill -f "dnsmasq -C $STATE_DIR/dnsmasq.conf" 2>/dev/null || true

    fw_close "$port"

    iw dev "$AP" del 2>/dev/null || true

    # Leave the NM unmanaged rule in place (harmless, ap0-specific); do not
    # touch the STA, which stays under NetworkManager.

    rm -rf "$STATE_DIR"
    log "concurrent hotspot torn down"
}

case "$cmd" in
    detect) cmd_detect ;;
    start)
        sta="${2:-}"; port="${3:-}"
        [ -n "$sta" ] && [ -n "$port" ] || usage
        cmd_start "$sta" "$port"
        ;;
    stop) port="${2:-45333}"; cmd_stop "$port" ;;
    *) usage ;;
esac
