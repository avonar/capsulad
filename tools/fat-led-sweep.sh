#!/bin/sh
# Fat Capsula separate RGB indicator evidence collector (AW2013, led37-led39).
#
# Purpose:
#   - identify which physical color each LED-class channel drives
#   - record level response (threshold, linearity, white balance)
#   - record output ownership, trigger state and write failures
#
# Device evidence (Capsule-14) established led37=red, led38=green, led39=blue;
# equal values looked neutral white with a slight blue cast. The script still
# treats the channel names as unlabelled so another unit can be checked without
# trusting the calibration.
#
# Run as root on the device (stock ADB shell is root):
#
#   adb push tools/fat-led-sweep.sh /data/local/tmp/
#   adb shell sh /data/local/tmp/fat-led-sweep.sh | tee fat-led-evidence.txt
#
# Optional environment:
#   BASE=/sys/class/leds
#   CHANNELS="led37 led38 led39"
#   STEP=0.03        fade step delay, seconds
#   HOLD=0.6         fade peak hold, seconds
#   MAP_HOLD=4       hold per single-channel mapping test, seconds
#   LEVEL_HOLD=1.2   hold per staircase level, seconds
#   LEVELS="0 8 16 32 64 128 192 255"
#   PAUSE=0          set 1 to wait for Enter after each mapping hold
#   RING_LOAD=0      set 1 to also drive led1-led36 during indicator steps to
#                    look for I2C contention; skipped while capsulad or
#                    voice-agent runs, because the ring must have one owner
#   RING_LEVEL=32    ring brightness used by RING_LOAD
#
# The script restores original brightness and trigger values on exit. It only
# writes led1-led36 when RING_LOAD=1 and neither capsulad nor voice-agent is
# running.
set -u

BASE=${BASE:-/sys/class/leds}
CHANNELS=${CHANNELS:-"led37 led38 led39"}
STEP=${STEP:-0.03}
HOLD=${HOLD:-0.6}
MAP_HOLD=${MAP_HOLD:-4}
LEVEL_HOLD=${LEVEL_HOLD:-1.2}
LEVELS=${LEVELS:-"0 8 16 32 64 128 192 255"}
PAUSE=${PAUSE:-0}
RING_LOAD=${RING_LOAD:-0}
RING_LEVEL=${RING_LEVEL:-32}

saved_brightness=""
saved_trigger=""
saved_ring_brightness=""
saved_ring_trigger=""
write_failures=0
ring_write_failures=0
ring_ready=0
ring_tick=0
ring_channels=""

say() {
    printf '%s\n' "$*"
}

fail() {
    echo "fat-led-sweep: $*" >&2
    exit 1
}

active_trigger() {
    at_trig=$(cat "$BASE/$1/trigger" 2>/dev/null) || return 0
    case "$at_trig" in
    *\[*\]*)
        at_before=${at_trig#*\[}
        printf '%s\n' "${at_before%%\]*}"
        ;;
    esac
}

write_brightness() {
    wb_led=$1
    wb_value=$2
    if printf '%s\n' "$wb_value" >"$BASE/$wb_led/brightness" 2>/dev/null; then
        return 0
    fi
    write_failures=$((write_failures + 1))
    echo "WRITE FAIL brightness $wb_led=$wb_value" >&2
    return 1
}

write_ring_level() {
    wrl_value=$1
    for wrl_led in $ring_channels; do
        if ! printf '%s\n' "$wrl_value" >"$BASE/$wrl_led/brightness" 2>/dev/null; then
            ring_write_failures=$((ring_write_failures + 1))
            echo "WRITE FAIL ring $wrl_led=$wrl_value" >&2
        fi
    done
}

ring_load_tick() {
    [ "$ring_ready" = 1 ] || return 0
    if [ "$ring_tick" = 0 ]; then
        ring_tick=1
        write_ring_level "$RING_LEVEL"
    else
        ring_tick=0
        write_ring_level "$((RING_LEVEL / 2))"
    fi
}

zero_indicator() {
    for zi_led in $CHANNELS; do
        write_brightness "$zi_led" 0
    done
}

restore() {
    for r_item in $saved_brightness; do
        r_led=${r_item%%=*}
        r_value=${r_item#*=}
        printf '%s\n' "$r_value" >"$BASE/$r_led/brightness" 2>/dev/null || true
    done
    for r_item in $saved_trigger; do
        r_led=${r_item%%=*}
        r_value=${r_item#*=}
        [ -n "$r_value" ] && printf '%s\n' "$r_value" >"$BASE/$r_led/trigger" 2>/dev/null || true
    done
    for r_item in $saved_ring_brightness; do
        r_led=${r_item%%=*}
        r_value=${r_item#*=}
        printf '%s\n' "$r_value" >"$BASE/$r_led/brightness" 2>/dev/null || true
    done
    for r_item in $saved_ring_trigger; do
        r_led=${r_item%%=*}
        r_value=${r_item#*=}
        [ -n "$r_value" ] && printf '%s\n' "$r_value" >"$BASE/$r_led/trigger" 2>/dev/null || true
    done
    saved_brightness=""
    saved_trigger=""
    saved_ring_brightness=""
    saved_ring_trigger=""
}

wait_enter() {
    [ "$PAUSE" = 1 ] || return 0
    printf 'Press Enter to continue... '
    read -r _ || true
    say ""
}

running() {
    pgrep "^$1$" >/dev/null 2>&1
}

[ -d "$BASE" ] || fail "$BASE not found; run this on the Fat Capsula"
for led in $CHANNELS; do
    [ -e "$BASE/$led/brightness" ] || fail "$BASE/$led/brightness missing"
done

first_led=${CHANNELS%% *}
MAX=$(cat "$BASE/$first_led/max_brightness" 2>/dev/null || true)
[ -n "$MAX" ] || MAX=255
STEPV=$((MAX / 17))
[ "$STEPV" -gt 0 ] || STEPV=1

for led in $CHANNELS; do
    brightness=$(cat "$BASE/$led/brightness" 2>/dev/null || echo unknown)
    trigger=$(active_trigger "$led")
    saved_brightness="$saved_brightness $led=$brightness"
    saved_trigger="$saved_trigger $led=$trigger"
done

trap 'restore' 0
trap 'exit 130' INT TERM HUP

compat=""
[ -r /proc/device-tree/compatible ] && compat=$(tr '\0' ' ' </proc/device-tree/compatible 2>/dev/null)
case "$compat" in
*rockchip,rk3308-evb-dmic-pdm-v13*) ;;
*) say "warning: expected the Fat Capsula compatible string; continuing" ;;
esac

caps_running=0
vendor_running=0
supervisor_running=0
running capsulad && caps_running=1
running voice-agent && vendor_running=1
running sysmon && supervisor_running=1

uid=$(grep '^Uid:' /proc/self/status 2>/dev/null | cut -f2)
[ -n "$uid" ] || uid=unknown

say "device compatible: ${compat:-unknown}"
say "kernel: $(uname -r)  uid: $uid"
say "processes: capsulad=$caps_running voice-agent=$vendor_running sysmon=$supervisor_running"
if [ "$vendor_running" = 1 ]; then
    say "warning: voice-agent is running and may overwrite led37-led39"
fi

say "holders of LED character devices:"
found=0
for procdir in /proc/[0-9]*; do
    [ -d "$procdir" ] || continue
    pid=${procdir#/proc/}
    [ "$pid" = "$$" ] && continue
    comm=$(cat "$procdir/comm" 2>/dev/null) || continue
    for fdlink in "$procdir"/fd/*; do
        [ -L "$fdlink" ] || continue
        target=$(readlink "$fdlink" 2>/dev/null) || continue
        case "$target" in
        *led_multi_ctrl* | *topleds*)
            say "  pid=$pid comm=$comm fd=${fdlink##*/} -> $target"
            found=1
            ;;
        esac
    done
done
[ "$found" = 1 ] || say "  none"
if [ -e /dev/led_multi_ctrl ]; then
    say "device /dev/led_multi_ctrl: $(ls -l /dev/led_multi_ctrl 2>/dev/null)"
else
    say "device /dev/led_multi_ctrl: absent"
fi

say "initial indicator state:"
for led in $CHANNELS; do
    say "  $led brightness=$(cat "$BASE/$led/brightness" 2>/dev/null) trigger=$(cat "$BASE/$led/trigger" 2>/dev/null)"
done
say "$first_led sysfs link: $(readlink "$BASE/$first_led" 2>/dev/null || echo unknown)"

if [ "$RING_LOAD" = 1 ]; then
    if ! command -v pgrep >/dev/null 2>&1; then
        say "ring load skipped: pgrep is not available to check for a running owner"
    elif [ "$caps_running" = 1 ] || [ "$vendor_running" = 1 ] || [ "$supervisor_running" = 1 ]; then
        say "ring load skipped: capsulad, voice-agent or sysmon is running; the ring must have one owner"
    else
        n=1
        while [ "$n" -le 36 ]; do
            ring_channels="$ring_channels led$n"
            n=$((n + 1))
        done
        ring_ok=1
        for led in $ring_channels; do
            if [ ! -e "$BASE/$led/brightness" ]; then
                say "ring load skipped: $BASE/$led/brightness missing"
                ring_ok=0
                break
            fi
        done
        if [ "$ring_ok" = 1 ]; then
            for led in $ring_channels; do
                brightness=$(cat "$BASE/$led/brightness" 2>/dev/null || echo unknown)
                trigger=$(active_trigger "$led")
                saved_ring_brightness="$saved_ring_brightness $led=$brightness"
                saved_ring_trigger="$saved_ring_trigger $led=$trigger"
                printf 'none\n' >"$BASE/$led/trigger" 2>/dev/null || true
            done
            ring_ready=1
            say "ring load enabled: led1-led36 at brightness $RING_LEVEL during indicator steps"
        fi
    fi
fi

for led in $CHANNELS; do
    printf 'none\n' >"$BASE/$led/trigger" 2>/dev/null || say "warning: could not write $led trigger"
    now=$(active_trigger "$led")
    if [ -n "$now" ] && [ "$now" != none ]; then
        say "warning: $led trigger is [$now], not none; writes may be overridden"
    fi
done

say ""
say "== 1. Mapping: one channel at $MAX, the other two at 0 =="
say "Watch the LED and note the physical color; ignore the channel label."
for led in $CHANNELS; do
    zero_indicator
    write_brightness "$led" "$MAX"
    say "  driving $led at $MAX for ${MAP_HOLD}s"
    sleep "$MAP_HOLD"
    wait_enter
done
zero_indicator

say ""
say "== 2. Level response: each channel at ${LEVELS} =="
for led in $CHANNELS; do
    say "  -- $led"
    for level in $LEVELS; do
        zero_indicator
        write_brightness "$led" "$level"
        ring_load_tick
        say "     level=$level"
        sleep "$LEVEL_HOLD"
    done
done
zero_indicator

say ""
say "== 3. Combined channels: all three at ${LEVELS} =="
for level in $LEVELS; do
    for led in $CHANNELS; do
        write_brightness "$led" "$level"
    done
    ring_load_tick
    say "     all=$level (note tint as well as brightness)"
    sleep "$LEVEL_HOLD"
done
zero_indicator

say ""
say "== 4. Simultaneous fade: 0 -> $MAX -> 0 on all three =="
v=0
while [ "$v" -le "$MAX" ]; do
    for led in $CHANNELS; do
        write_brightness "$led" "$v"
    done
    ring_load_tick
    sleep "$STEP"
    v=$((v + STEPV))
done
sleep "$HOLD"
v=$MAX
while [ "$v" -ge 0 ]; do
    for led in $CHANNELS; do
        write_brightness "$led" "$v"
    done
    ring_load_tick
    sleep "$STEP"
    v=$((v - STEPV))
done
zero_indicator

say ""
say "--- EVIDENCE SUMMARY ---"
say "compatible: ${compat:-unknown}"
say "kernel: $(uname -r)"
say "initial brightness:$saved_brightness"
say "initial triggers:$saved_trigger"
restore
say "final indicator state:"
for led in $CHANNELS; do
    say "  $led brightness=$(cat "$BASE/$led/brightness" 2>/dev/null) trigger=$(cat "$BASE/$led/trigger" 2>/dev/null)"
done
say "write_failures=$write_failures"
if [ "$RING_LOAD" = 1 ]; then
    say "ring_ready=$ring_ready ring_write_failures=$ring_write_failures"
fi
say ""
say "Record in the evidence doc: observed color for led37/led38/led39, the"
say "visible threshold at each level, white tint at 64/128/255, flicker, and"
say "whether ring load changed indicator timing or produced write failures."
