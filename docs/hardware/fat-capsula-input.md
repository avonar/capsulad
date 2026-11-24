# Fat Capsula input (RK3308 `evb-dmic-pdm-v13` stock probe)

Read-only stock-state evidence for input devices on one Fat Capsula unit, collected over
ADB (serial `$FAT_ADB_SERIAL` used only as transport; do not record the value). The ADB
inventory labels the device `Nexus_4`/`occam`/`mako`; that alias is not trusted. This is a
**support/evidence note only**: it does not change the Mini capability matrix, behavior
contract or certification claims.

Proof levels used: **probe** (kernel/device-tree/proc state), **backend inference**
(what a future backend would derive), **digital output** (captured stream), and
**unverified** (electrical/optical/behavior not measured). User physical observations are
kept separate from probe evidence and from backend inference.

## Input inventory

| Node | evdev | Name | Type | Evidence |
|---|---|---|---|---|
| `/dev/input/event0` | `hy46xx_ts` | `hy46xx_ts` | capacitive touch, coordinate-capable | probe |
| `/dev/input/event1` | `gpio-keys` | `gpio-keys` | single `mute` switch | probe |

`/proc/bus/input/devices` reports `hy46xx_ts` with `EV=b` (`EV_SYN|EV_KEY|EV_ABS`) and
`KEY=400 ...` (`BTN_TOUCH`, 0x14a), `ABS=261800000000000`; `gpio-keys` with
`EV=21` (`EV_SYN|EV_SW`) and `SW=10` (bit 4 = `SW_MICROPHONE_INSERT`).

## Touch panel: `hy46xx_ts` / `hy461x`

Device-tree node: `/proc/device-tree/i2c@ff050000/hy461x_ts@38`.

| Fact | Value | Level |
|---|---|---|
| Compatible | `qcom,hy461x` | probe |
| I2C bus | `i2c@ff050000` (Rockchip I2C, `clock-frequency` 400000 Hz), `status = okay` | probe |
| I2C address | `0x38` (`reg`) | probe |
| IRQ GPIO | phandle `0x1a` pin `0x0f` (15) | probe |
| Reset GPIO | phandle `0x1a` pin `0x14` (20) | probe |
| Hard/soft reset delay | 100 ms (`qcom,hard-reset-delay-ms`, `qcom,soft-reset-delay-ms`) | probe |
| Coordinate maxima (DT only) | `qcom,max-x = 0x226` (550), `qcom,max-y = 0x226` (550) | probe |
| Live EVIOCGABS ranges (read-only, no grab) | `ABS_MT_SLOT` 0..4; `ABS_MT_TOUCH_MAJOR` 0..255; `ABS_MT_POSITION_X/Y` 0..550; `ABS_MT_TRACKING_ID` 0..65535 | probe (digital) |
| Coordinate minima / disc | EVIOCGABS confirms descriptor X/Y 0–550 and slot 0..4; physical orientation and active disc unmeasured | probe (digital) |
| EV_ABS mask | `ABS_MT_SLOT`, `ABS_MT_TOUCH_MAJOR`, `ABS_MT_POSITION_X`, `ABS_MT_POSITION_Y`, `ABS_MT_TRACKING_ID` | probe |
| Pressure axis | none (`ABS_MT_PRESSURE` not advertised) | probe |
| Protocol | Slot and tracking ID axes indicate MT protocol B. The current capsulad evdev reader ignores slots and emits a single contact with ID 0. | backend inference |

EVIOCGABS confirms descriptor X/Y 0–550 (and slot 0..4, touch major 0..255, tracking id
0..65535); the device tree supplied the same X/Y maxima. Physical orientation and the active
disc are unmeasured. There is no userspace calibration or sysfs `absinfo` on this kernel, so
these are descriptor-level facts only. Do not advertise `coordinates_available`/`full_raw_available`
as fully validated until slot handling and labelled traces are exercised.

## Physical microphone switch

Device-tree node: `/proc/device-tree/gpio-keys/mute`.

| Fact | Value | Level |
|---|---|---|
| Node name / label | `mute` / `mute` | probe |
| `linux,code` | `4` (`SW_MICROPHONE_INSERT`) | probe |
| `linux,input-type` | `5` (`EV_SW`) | probe |
| GPIO | phandle `0x1a`, pin `0x15` (21) | probe |
| Raw DT GPIO flags (third u32 of `gpios`) | `0` (active-high polarity field; physical on/off mapping still unverified) | probe |
| evdev capability | `EV_SW` only, `SW=0x10` (bit 4) | probe |
| EVIOCGSW (read-only, no grab) | raw `0x10` (bit 4 / `SW_MICROPHONE_INSERT` = 1) at probe time; polarity/labelled position still unknown | probe (digital) |

**EV_SW handling (required).** Treat this as latched state, not a key. Read initial state with
`EVIOCGSW` before any event, and re-read with `EVIOCGSW` after `SYN_DROPPED`, reconciling event
order with the re-read state. Confirm physical ↔ logical polarity with a labelled trace before
mapping. Effective mute must **fail closed** when polarity/state is unknown. Keep the software
mute preference separate from the switch state. Close active captures on mute. Do not claim the
switch electrically cuts the microphone.

**No output gate.** Rockchip profiles fill `MicEnableGPIO <= 0` with the Mini value (21), so a
Fat profile must set an explicit no-output-gate semantic (`MicEnableGPIO = 0` with
`hardware_mute = false`/no gate), not rely on the fallback. Do not write `/sys/class/gpio/gpio21/value`.

The user observes a physical microphone switch instead of a software-controlled button; LED ring
and other non-input observations are in [fat-capsula-platform.md](fat-capsula-platform.md).

## User physical observations (input only)

Input-relevant observations only; LED/display/audio observations are in
[fat-capsula-platform.md](fat-capsula-platform.md).

- Full round touch panel (no segment display).
- Clockwise rotation increases volume, counter-clockwise decreases volume.
- Horizontal swipes skip tracks.
- Physical microphone switch instead of a software-controlled button.

These are observations, not measurements; gesture recognition is unvalidated.

## Backend inferences

- The evdev layer (`internal/backend/linuxdev`) can reuse `ProbeEvdev` for
  `/dev/input/event*`: it opens both nodes and can read axes via `EVIOCGABS`. It must **not**
  advertise `FullRaw=true` until slot handling and axis ranges have been exercised; current code
  ignores slot and emits a fixed contact 0. `Caps()` sets `FullPanel=true` whenever a device exists.
Handle the switch through the latched EV_SW path above, not as `mic_toggle`. Reuse the existing
effective-mute and stream-cleanup behavior without overriding the independent software preference
or driving a GPIO.

## Where Mini assumptions cannot follow

1. **No five-key panel.** The Mini model assumes five discrete keys (north/east/
   south/west/centre) and infers gestures from ordered key edges with no coordinates.
   Fat has one switch plus a coordinate surface; the Mini gesture resolver's key-edge
   shadow cannot be reused verbatim. Any future recognizer must be validated against
   labelled traces; do not invent gesture names or thresholds here.
2. **No centre key as gesture anchor.** The Mini's centre-gate and chain gestures
   depend on `center` (0x2c0/0x246). Fat has no such key, so those forms have no
   direct equivalent. Preserve existing framework capture/gesture routing; map only
   after evidence.
3. **Volume is not a tap.** On the Mini a volume edge is indistinguishable from a
   volume tap; on Fat, volume changes come from rotation, so a volume "tap" has no
   meaning. The no-deferral, immediate-action contract needs a new mapping.
4. **Orientation unknown.** CW/CCW volume direction and horizontal skip direction are
   user observations only; axis signs and rotation origin are unverified. The Mini
   rule "direction is never inverted from a single passive trace" applies here too.
5. **No segment display.** `display.segment.*` resources and the 4x7-segment map do
   not apply; only the IS31 array (and AW2013 indicator) are available.
6. **No `/dev/topleds`.** The Mini ring channel map and WS2812B driver path do not
   apply; LED geometry must be measured.

## Labelled-trace procedure (coordinate with parent)

`getevent` is not installed. Use targeted ioctls and bounded captures, with per-FD queues
(no exclusive grab), unique temp files per run, and explicit cleanup/reporting.

- Establish baseline state with `EVIOCGSW` on event1 (initial latched switch state) and
  `EVIOCGABS` on event0 for each axis (min/max/fuzz/flat/resolution). These do not consume
  the event queue.
- For each labelled action, open event0/event1 without `EVIOCGRAB`, capture for a bounded
  window using unique host/device temp filenames, then close FDs and remove temp files.
  Report byte counts and whether output was truncated by the capture limit.
- Use separate physical authorization for any control movement; software may only observe.
- Requested labelled actions: touch centre; CW and CCW rotation; horizontal travel in each
  direction; mute switch on/off. Do not request a baseline "event-free" capture to infer
  switch state (idle window cannot establish it).

**Prior attempt disclosure.** A 3 s raw capture was attempted on `/dev/input/event0` and
`/dev/input/event1` into `/tmp/ev0.bin` and `/tmp/ev1.bin` (24-byte records). Both files
were 0 bytes (no labelled events captured); the USB serial dropped before cleanup could be
verified. Follow-up check after reconnect found both files absent, so cleanup is complete.

## Tiny read-only helper (reproducible outline)

No `getevent`/`evtest` utility exists on the image. A temporary no-cgo Go program was built on
the host and run from device scratch only; it is not part of the project.

Linux ioctl encodings used:
- `EVIOCGABS(abs)` = `_IOR('E', 0x40+abs, 24)` → `0x80184540 | abs` (24-byte
  `struct input_absinfo`: value, min, max, fuzz, flat, resolution, each `int32`).
- `EVIOCGSW(len)` = `_IOR('E', 0x1b, len)` → for `len=8` (one `unsigned long`):
  `0x8008451b`.

Observed output:
```
ABS 47 (SLOT): 0..4
ABS 48 (TOUCH_MAJOR): 0..255
ABS 53 (POSITION_X): 0..550
ABS 54 (POSITION_Y): 0..550
ABS 57 (TRACKING_ID): 0..65535
EVIOCGSW: 0x10 (bit 4 = 1)
```
No input injection, no grab, no settings or process changes. Host scratch `/tmp/fatprobe` and
device scratch `/data/local/tmp/fatprobe` were removed after the run.

## Open gates

- Polarity and init state of the microphone switch.
- Coordinate origin, orientation and active disc of the touch panel.
- Multi-touch slot usage not exercised (5 slots available, 0..4); contact major units unverified.
- Whether the mute switch electrically cuts the microphone or only signals software.
- Multi-touch behavior and maximum simultaneous contacts.
- No capsulad or app binary was run on this unit; ABI evidence only.

```sh
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/bus/input/devices'
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/device-tree/model; tr "\0" " " < /proc/device-tree/compatible'
adb -s "$FAT_ADB_SERIAL" shell 'cd /proc/device-tree/i2c@ff050000/hy461x_ts@38; for f in *; do echo "== $f"; hexdump -C "$f"; done'
adb -s "$FAT_ADB_SERIAL" shell 'cd /proc/device-tree/gpio-keys/mute; for f in *; do echo "== $f"; hexdump -C "$f"; done'
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/bus/i2c/drivers/hy46xx_ts; ls /sys/devices/virtual/input/input0'
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/class/gpio; ls /sys/class/input'
```
