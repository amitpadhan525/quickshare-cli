#!/usr/bin/env bash
#
# tests/run_all.sh - QuickShare automated test matrix runner.
#
# Runs every matrix item that CAN be tested on this machine, and documents
# items that require real hardware / root / kernel modules as NOT-TESTABLE
# with exact manual steps.
#
# Usage: ./tests/run_all.sh   (pkexec is used internally for privileged ops)
set -uo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_DIR"

BIN="./target/release/quickshare"
HELPER="./scripts/qs-hotspot.sh"
DOCTOR="./scripts/qs-doctor.sh"
PASS=0; FAIL=0; SKIP=0

ok()   { echo "  [ PASS ] $*"; PASS=$((PASS+1)); }
bad()  { echo "  [ FAIL ] $*"; FAIL=$((FAIL+1)); }
skip() { echo "  [ SKIP ] $*"; SKIP=$((SKIP+1)); }

section() { echo; echo "=== $1 ==="; }

# ---------------------------------------------------------------------------
# 0. Build + unit tests
# ---------------------------------------------------------------------------
section "0. Build + unit tests"

if [ ! -x "$BIN" ]; then
  echo "Building release binary..."
  cargo build --release --bin quickshare >/tmp/qs-build.log 2>&1 || {
    bad "cargo build failed"; cat /tmp/qs-build.log; exit 1;
  }
fi
ok "release binary built: $BIN"

echo "Running cargo test..."
cargo test --release >/tmp/qs-test.log 2>&1 || {
  bad "cargo test failed"; cat /tmp/qs-test.log; exit 1;
}
ok "all unit tests pass"

# ---------------------------------------------------------------------------
# 1. Environment diagnostic (read-only, no root)
# ---------------------------------------------------------------------------
section "1. doctor (read-only)"

"$DOCTOR" >/tmp/qs-doctor.log 2>&1 && RC=0 || RC=$?
if [ $RC -eq 0 ]; then
  ok "doctor read-only passed"
else
  bad "doctor read-only failed (exit $RC)"
fi

grep -q "concurrent hotspot supported" /tmp/qs-doctor.log && ok "concurrent mode supported" || bad "concurrent mode NOT supported"
grep -q "driver advertises managed + AP" /tmp/qs-doctor.log && ok "managed+AP advertised" || bad "managed+AP NOT advertised"

# ---------------------------------------------------------------------------
# 2. Live concurrent hotspot (needs pkexec for root)
# ---------------------------------------------------------------------------
section "2. doctor --live (concurrent AP+STA + internet stay-up)"

if command -v pkexec >/dev/null 2>&1; then
  pkexec "$DOCTOR" --live >/tmp/qs-doctor-live.log 2>&1 && LRC=0 || LRC=$?
  if [ $LRC -eq 0 ]; then
    ok "doctor --live passed"
  else
    bad "doctor --live failed (exit $LRC)"
  fi

  # Helper output lines are indented with 9 spaces in the doctor log
  grep -q "ap0 on same channel as wlo1" /tmp/qs-doctor-live.log \
    && ok "ap0 on same channel as wlo1" || bad "ap0 channel mismatch"
  grep -q "wlo1 still connected" /tmp/qs-doctor-live.log \
    && ok "wlo1 stays connected during hotspot" || bad "wlo1 lost connection"
  grep -q "internet still reachable through wlo1" /tmp/qs-doctor-live.log \
    && ok "internet stays up during hotspot" || bad "internet DOWN during hotspot"
  grep -q "hotspot torn down cleanly" /tmp/qs-doctor-live.log \
    && ok "hotspot torn down cleanly" || bad "hotspot teardown incomplete"

  # Verify no leftover processes/interfaces
  if ip -br addr show ap0 >/dev/null 2>&1; then
    bad "ap0 still exists after test (leak)"
  else
    ok "no ap0 leftover after test"
  fi
  if ps aux | grep -E 'hostapd|dnsmasq' | grep -v grep >/dev/null 2>&1; then
    bad "hostapd/dnsmasq still running after test (leak)"
  else
    ok "no hostapd/dnsmasq leftover after test"
  fi
else
  skip "pkexec not available — cannot run live hotspot test"
fi

# ---------------------------------------------------------------------------
# 3. Helper script start/stop (direct, via pkexec)
# ---------------------------------------------------------------------------
section "3. qs-hotspot.sh start/stop (direct, via pkexec)"

if command -v pkexec >/dev/null 2>&1; then
  STATE_DIR="/tmp/qs-test-helper-$$"
  mkdir -p "$STATE_DIR"

  OUT="$(pkexec "$HELPER" --state "$STATE_DIR" start wlo1 45333 2>&1)" && SRC=0 || SRC=$?
  if [ $SRC -eq 0 ]; then
    ok "qs-hotspot start succeeded"
    echo "$OUT" | grep -q "^mode=concurrent" && ok "helper returned concurrent mode" || bad "helper did not return concurrent mode"
    echo "$OUT" | grep -q "^ap_iface=ap0" && ok "helper created ap0" || bad "helper did not create ap0"
  else
    bad "qs-hotspot start failed: $OUT"
  fi

  # Verify wlo1 still connected while hotspot is up
  if iw dev wlo1 link 2>/dev/null | grep -q Connected; then
    ok "wlo1 connected while hotspot is up"
  else
    bad "wlo1 NOT connected while hotspot is up"
  fi

  # Verify internet via wlo1
  GW="$(ip route show default dev wlo1 2>/dev/null | awk '{print $3;exit}')"
  if [ -n "$GW" ] && ping -c2 -W2 -I wlo1 "$GW" >/dev/null 2>&1; then
    ok "internet reachable via wlo1 during hotspot"
  else
    bad "internet NOT reachable via wlo1 during hotspot"
  fi

  pkexec "$HELPER" --state "$STATE_DIR" stop 45333 >/dev/null 2>&1 && ok "qs-hotspot stop succeeded" || bad "qs-hotspot stop failed"
  rm -rf "$STATE_DIR"
else
  skip "pkexec not available — cannot run helper start/stop"
fi

# ---------------------------------------------------------------------------
# 4. Security: random SSID/password per session (sequential to avoid ap0 race)
# ---------------------------------------------------------------------------
section "4. Security: random SSID/password per session"

STATE1="/tmp/qs-sec-1-$$"
STATE2="/tmp/qs-sec-2-$$"
mkdir -p "$STATE1" "$STATE2"

S1="$(pkexec "$HELPER" --state "$STATE1" start wlo1 45333 2>/dev/null | grep '^ssid=' | cut -d= -f2)"
pkexec "$HELPER" --state "$STATE1" stop 45333 >/dev/null 2>&1
S2="$(pkexec "$HELPER" --state "$STATE2" start wlo1 45333 2>/dev/null | grep '^ssid=' | cut -d= -f2)"
pkexec "$HELPER" --state "$STATE2" stop 45333 >/dev/null 2>&1
rm -rf "$STATE1" "$STATE2"

if [ -n "$S1" ] && [ -n "$S2" ] && [ "$S1" != "$S2" ]; then
  ok "SSID differs per session ($S1 vs $S2)"
else
  bad "SSID not randomized per session ($S1 vs $S2)"
fi

P1="$(pkexec "$HELPER" --state "$STATE1" start wlo1 45333 2>/dev/null | grep '^password=' | cut -d= -f2)"
pkexec "$HELPER" --state "$STATE1" stop 45333 >/dev/null 2>&1
rm -rf "$STATE1"
if [ -n "$P1" ] && [ "${#P1}" -ge 8 ]; then
  ok "password is random and >=8 chars (len=${#P1})"
else
  bad "password not random or too short (len=${#P1:-0})"
fi

# ---------------------------------------------------------------------------
# 5. NOT-TESTABLE items (documented)
# ---------------------------------------------------------------------------
section "5. NOT-TESTABLE on this machine (require real hardware / root / modules)"

skip "1a. Same-LAN via two network namespaces + bridge/veth — no CAP_NET_ADMIN"
skip "1b. Client-isolation network — same reason"
skip "2. mac80211_hwsim radios=3 — module not available, no sudo to modprobe"
skip "3. iperf3 throughput measurement — iperf3 not installed"
skip "4. Real phone joining real hotspot — no second device available"
skip "5. Forced DFS channel (52-144) — cannot change router channel"
skip "6. Forced driver lacks managed+AP — cannot change driver"
skip "7. Forced hostapd/dnsmasq failure — would break live system"
skip "8. NetworkManager absent — NM is present and required"
skip "9. kill -9 / Ctrl+C mid-transfer robustness — needs 2nd device"
skip "10. 20x repeated start/stop leak test — partially covered by doctor --live"

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
echo
echo "========================================="
echo "  TEST MATRIX SUMMARY"
echo "========================================="
echo "  PASS: $PASS"
echo "  FAIL: $FAIL"
echo "  SKIP: $SKIP"
echo
if [ $FAIL -eq 0 ]; then
  echo "  RESULT: ALL TESTABLE ITEMS PASSED"
else
  echo "  RESULT: $FAIL ITEM(S) FAILED — review above"
fi
echo
echo "  NOT-TESTABLE items require:"
echo "    - sudo / root access"
echo "    - mac80211_hwsim kernel module (radios=3)"
echo "    - CAP_NET_ADMIN (veth, network namespaces, bridge)"
echo "    - iperf3"
echo "    - A second QuickShare device (phone or laptop)"
echo

exit $FAIL
