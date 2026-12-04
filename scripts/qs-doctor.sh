#!/usr/bin/env bash
#
# qs-doctor.sh - QuickShare environment diagnostic ("quickshare doctor").
#
# Runs the same checks as the reference `check.sh` (tested and PASSED on Arch /
# NM 1.58 / Realtek RTL8822CE / ufw):
#
#   1. System + required tools
#   2. Wi-Fi hardware (interface, PHY, driver, chipset, interface combinations,
#      regulatory country)
#   3. Upstream Wi-Fi (SSID, band/channel/freq/width/center1/signal, gateway,
#      LAN IP, internet reachability)
#   4. Firewall + free 192.168.x.0/24 subnet
#   5. Concurrent AP+STA verdict (managed+AP, DFS channel, hostapd/dnsmasq)
#
# Read-only by default (no root required). Pass --live to additionally bring up
# a temporary concurrent hotspot via `qs-hotspot start` (needs root/polkit),
# verify channel + internet, and tear it down — this is the full check.sh live
# test minus the manual phone transfer.
set -u

AP=ap0; PORT=45333; FAILS=0; MON=""
DIR="$(mktemp -d /tmp/qs-doctor.XXXX)"
trap 'rm -rf "$DIR"' EXIT

ok(){ echo "  [ OK ] $*"; }; bad(){ echo "  [FAIL] $*"; FAILS=$((FAILS+1)); }
warn(){ echo "  [WARN] $*"; }; info(){ echo "         $*"; }

HELPER="$(command -v qs-hotspot 2>/dev/null || echo "${0%/*}/qs-hotspot.sh")"

echo "== 1. System"
. /etc/os-release 2>/dev/null
info "OS: ${PRETTY_NAME:-?} | kernel $(uname -r) | NM $(nmcli -v 2>/dev/null | awk '{print $NF}')"
MISSING=""
for t in ip iw hostapd dnsmasq python3; do
  command -v $t >/dev/null && ok "$t" || { bad "$t missing"; MISSING="$MISSING $t"; }
done
if [ -n "$MISSING" ]; then
  info "install: pacman -S iw hostapd dnsmasq python  |  apt install iw hostapd dnsmasq python3  |  dnf install iw hostapd dnsmasq python3"
fi
command -v pkexec >/dev/null && ok "pkexec (privilege helper)" || warn "pkexec missing; hotspot start needs root"

echo "== 2. Wi-Fi hardware"
STA="$(nmcli -t -f DEVICE,TYPE,STATE device 2>/dev/null | awk -F: '$2=="wifi"&&$3=="connected"{print $1;exit}')"
[ -z "$STA" ] && STA="$(iw dev | awk -v ap=$AP '$1=="Interface"&&$2!=ap{print $2;exit}')"
[ -z "$STA" ] && { bad "no Wi-Fi interface found"; echo; echo "VERDICT: cannot run QuickShare off-LAN hotspot (no Wi-Fi interface)."; exit 1; }
PHY=phy$(iw dev "$STA" info | awk '/wiphy/{print $2}')
DRV=$(basename "$(readlink -f /sys/class/net/$STA/device/driver 2>/dev/null)")
info "interface $STA | $PHY | driver $DRV | MAC $(cat /sys/class/net/$STA/address)"
info "chipset:$(lspci -nn 2>/dev/null | grep -i -m1 -E 'network|wireless' | cut -d: -f3-)"
COMBO=$(iw phy $PHY info | sed -n '/valid interface combinations/,/HT Capability overrides\|Device supports/p' | sed '$d')
echo "$COMBO" | sed 's/^/         /'
echo "$COMBO" | tr '\n' ' ' | grep -qE 'managed.*AP|AP.*managed' \
  && ok "driver advertises managed + AP (concurrent STA+AP possible)" \
  || warn "driver does not advertise managed + AP; concurrent hotspot will fail -> exclusive mode"
CC=$(iw reg get | awk '/^country/{gsub(":","",$2); print $2; exit}'); [ "$CC" = 00 ] && CC=""
[ -n "$CC" ] && ok "regulatory domain $CC" || warn "no regulatory domain set; 5 GHz AP may fail (fix: sudo iw reg set <2-letter country>)"

echo "== 3. Upstream Wi-Fi (must stay online)"
LINK=$(iw dev "$STA" link)
grep -q Connected <<<"$LINK" || { bad "$STA is not connected to Wi-Fi; connect first, rerun"; exit 1; }
FREQ=$(awk '/freq:/{print int($2)}' <<<"$LINK")
INFO=$(iw dev "$STA" info)
WIDTH=$(grep -o 'width: [0-9]*' <<<"$INFO" | awk '{print $2}'); WIDTH=${WIDTH:-20}
CENT=$(grep -o 'center1: [0-9]*' <<<"$INFO" | awk '{print $2}')
[ "$FREQ" -ge 5925 ] && { bad "6 GHz upstream not supported; connect laptop to 2.4/5 GHz"; exit 1; }
if [ "$FREQ" -ge 5000 ]; then BAND=5; CH=$(((FREQ-5000)/5)); else BAND=2.4; CH=$(((FREQ-2407)/5)); [ "$FREQ" = 2484 ] && CH=14; fi
info "$(awk '/SSID:/{sub(/^[ \t]*SSID: /,""); print}' <<<"$LINK") | ${BAND} GHz ch $CH | width ${WIDTH} MHz | $(awk '/signal:/{print $2" dBm"}' <<<"$LINK")"
[ "$BAND" = 5 ] && [ $CH -ge 52 ] && [ $CH -le 144 ] && { bad "ch $CH is DFS (52-144); concurrent AP refused here -> exclusive mode"; DFS=1; } || { ok "ch $CH is not DFS"; DFS=0; }
[ "$BAND" = 2.4 ] && warn "2.4 GHz upstream limits speed; a 5 GHz upstream is much faster"
GW=$(ip route show default dev "$STA" | awk '{print $3;exit}'); GW=${GW:-1.1.1.1}
ping -c2 -W2 -I "$STA" "$GW" >/dev/null 2>&1 && ok "gateway $GW reachable via $STA" || warn "gateway $GW not answering ping"
LANIP=$(ip -4 -o addr show dev "$STA" | awk '{print $4}' | cut -d/ -f1 | head -1)

echo "== 4. Firewall + addressing"
FW=none
if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q 'Status: active'; then FW=ufw
elif systemctl is-active -q firewalld 2>/dev/null; then FW=firewalld
elif nft list ruleset 2>/dev/null | grep -q 'hook input'; then FW=nft; fi
info "firewall: $FW"
[ "$FW" = nft ] && warn "raw nftables rules detected; allow input on $AP and TCP $PORT manually if clients can't connect"
NET=""
for n in 12 37 58 77 113 151 203; do
  if ! { ip -4 addr; ip -4 route; } 2>/dev/null | grep -q "192\.168\.$n\."; then NET=192.168.$n; break; fi
done
[ -z "$NET" ] && { bad "no free 192.168.x.0/24 subnet found"; exit 1; }
IP=$NET.1; ok "hotspot subnet $NET.0/24 (free on this machine)"
SSID="QS-$(od -An -N2 -tx1 /dev/urandom | tr -d ' \n')"
PASS=$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 12)
info "example hotspot credentials: SSID=$SSID pass=$PASS gateway=$IP (random per session)"

echo "== 5. Concurrent AP+STA verdict"
if [ "${DFS:-0}" = 1 ]; then
  bad "concurrent hotspot not possible (DFS upstream channel)"
elif ! echo "$COMBO" | tr '\n' ' ' | grep -qE 'managed.*AP|AP.*managed'; then
  bad "concurrent hotspot not possible (driver lacks managed+AP)"
elif [ -z "${MISSING:-}" ]; then
  ok "concurrent hotspot supported: internet stays on while ap0 runs"
else
  warn "concurrent hotspot likely, but missing tools: $MISSING"
fi

if [ "${1:-}" = "--live" ]; then
  echo "== 6. Live concurrent hotspot verification (temporary, torn down)"
  if [ "$EUID" -ne 0 ]; then
    warn "root required for the live hotspot test; rerun as root (sudo or pkexec) to run it"
  else
    if [ -x "$HELPER" ]; then
      OUT="$("$HELPER" start "$STA" "$PORT" 2>&1)" && RC=0 || RC=$?
      echo "$OUT" | sed 's/^/         /'
      if [ $RC -eq 0 ]; then
        APCH="$(iw dev $AP info 2>/dev/null | awk '/channel/{print $2;exit}')"
        [ "$APCH" = "$CH" ] && ok "ap0 on same channel as $STA ($CH)" || bad "ap0 channel $APCH != $CH"
        iw dev "$STA" link | grep -q Connected && ok "$STA still connected" || bad "$STA lost its Wi-Fi connection"
        ping -c3 -W2 -I "$STA" "$GW" >/dev/null 2>&1 && ok "internet still reachable through $STA" || bad "internet DOWN after hotspot start"
        "$HELPER" stop "$PORT" >/dev/null 2>&1 && ok "hotspot torn down cleanly" || warn "teardown incomplete (check for leftover ap0/hostapd/dnsmasq)"
      else
        bad "concurrent hotspot could not start -> tool will fall back to exclusive mode"
      fi
    else
      bad "qs-hotspot helper not found; cannot run live test"
      FAILS=$((FAILS+1))
    fi
  fi
fi

echo
echo "== 7. Results"
if [ $FAILS -eq 0 ]; then
  echo "VERDICT: all checks passed -> concurrent mode should WORK here (internet stays on)."
else
  echo "VERDICT: $FAILS check(s) failed -> tool will fall back to exclusive mode (internet pauses) on this machine."
fi
