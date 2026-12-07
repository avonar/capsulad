# Fat Capsula input (RK3308 `evb-dmic-pdm-v13` stock probe)

Read-only stock-state evidence for input devices on one Fat Capsula unit, collected over
ADB (serial `$FAT_ADB_SERIAL` used only as transport; do not record the value). The ADB
inventory labels the device `Nexus_4`/`occam`/`mako`; that alias is not trusted. This is a
**support/evidence note only**: it does not change the Mini capability matrix, behavior
contract or certification claims.

Proof levels used: **probe** (kernel/device-tree/proc state), **backend inference**
(software interpretation), **digital output** (captured stream), and **unverified**
(electrical/optical/behavior not measured). User physical observations are kept separate
from probe evidence and from backend inference.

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
| Coordinate minima / disc | EVIOCGABS confirms descriptor X/Y 0–550 and slot 0..4; active disc unmeasured | probe (digital) |
| EV_ABS mask | `ABS_MT_SLOT`, `ABS_MT_TOUCH_MAJOR`, `ABS_MT_POSITION_X`, `ABS_MT_POSITION_Y`, `ABS_MT_TRACKING_ID` | probe |
| Pressure axis | none (`ABS_MT_PRESSURE` not advertised) | probe |
| Protocol | Slot and tracking ID axes indicate MT protocol B. | probe |

EVIOCGABS confirms descriptor X/Y 0–550 (and slot 0..4, touch major 0..255, tracking id
0..65535); the device tree supplied the same X/Y maxima. On Capsule-14, operator-labelled
physical observations establish the normalized orientation transform `x = rawY`,
`y = 1 - rawX`. The Fat profile applies it once at event emission, so raw contact reports
and gesture recognition use the same transformed coordinates. The active disc and
multi-touch behavior remain unmeasured. The same transform is assumed for hardware-matched
Capsule-15, not verified on that revision.

The coordinate recognizer uses a profile-owned centre radius to classify the fixed
touchdown key in full capture. The Capsule-14 operator tested the centre radius and
gestures; the precise boundaries are not a cross-revision guarantee. Full capture emits
normalized raw reports and matching touchdown-key press/release edges without framework
panel actions. In partial capture a delayed single tap anywhere delivers `center` edges
and a tap; a rapid double tap delivers only `play_pause` edges. Directional swipes are
exclusive and circular movement controls framework volume.

A partial-capture contact held continuously for 700 ms emits a `hold` start at the
threshold and a `hold` end on its own lift instead of a tap; a swipe or circle cancels the
pending hold. A lift followed by a re-acquisition is rejoined only when the gap is at most
40 ms and the new touchdown is within 0.13 panel units of the lift (the measured split-contact
window below); a longer gap is missing evidence and stays two contacts. A tracking-ID relabel
that opens a slot just before the old slot lifts is the same physical contact. Any rejoin
cancels its hold, so fragments cannot add up to a 700 ms hold. A short-gap rejoin resolves at
most one tap; a tracking-ID relabel never resolves a bare tap or double tap, because the
identity change is the signature of a truncated hold. Both recovered forms may still resolve an
exclusive swipe or circle. The
same hold is the uncaptured framework action. It activates the selected assistant during the
hold, or drives the stopwatch hold gesture; hold-to-talk ends the turn on the matching lift,
hold-to-summon leaves it open, and a dismissing press consumes its hold and release.
Microphone mute gates activation in the wake layer: a hold that reaches the threshold while
muted does not activate and is not retried on unmute. A threshold timer still armed across an
unmute is evaluated against the then-current mute state, exactly like the key path; the input
layer keeps no press-time mute snapshot.

**Split-contact raw evidence (2026-12-07, digital).** The F10-1 and F10-2 uncaptured hold
trials in the `084225Z` bundle reported the one-second physical hold as several contacts of
107, 17, 18 and 10 ms (F10-1) and 78, 9 and 9 ms (F10-2), separated by 58, 132 and 616 ms
(F10-1) and 559 and 879 ms (F10-2) gaps. Those gaps are missing evidence, not a split contact:
they are not stitched and no hold is claimed for those trials. Circle trials split into 6–11
tracking IDs. Short, nearby fragments in the clockwise regression trace stitch into one
circle in host replay, stepping volume without the original stray media action. Not every
gap is short or nearby enough to stitch.

The `093223Z` retest changed tracking IDs across overlapping slots: slot 0 held the centre,
slot 1 opened 3.6 ms before slot 0 lifted, and every contact was gone by 174 ms (F10-1) and
187 ms (F10-2), before the 700 ms threshold and with no `SYN_DROPPED`. The rest of the
physical one-second hold produced no events at all, while the earlier `084225Z` hold reported
its real lift near 1 s. That is upstream controller/driver loss, not a framework timing
window: the framework cannot recover the missing hold, must not synthesize it, and now treats
the relabelled pair as one recovered contact that produces no bare media tap. Host unit tests
cover continuous-contact hold, release, cancellation, short-gap stitching, long-gap
separation and relabel suppression.

### Field retests

- **Physical circle observations:** three of four trials changed volume in the intended
  direction without a reported media interruption. One clockwise trial still paused
  intermittently; raw gaps of 49 and 220 ms exceeded the stitch window. The log did not
  identify the cause of the pause. The reported dirty version matched the prior capture
  and could not independently identify the installed binary.
- **Physical hold observations:** early attempts did not summon an assistant and the raw
  contacts ended before 700 ms. Those attempts also had no default assistant selected.
  The operator later reported that one-finger holds mostly summoned OpenCapsula once
  selected. This is not a measured activation-latency or hold-to-talk release result.
- **Hands-off digital capture:** during an episode of unintended input the untouched
  panel reported 120 new tracking contacts in eight seconds, with no `SYN_DROPPED`.
  In a separate hold trial the daemon logged three unintended previous-track actions.
  Ghost contacts are upstream of gesture interpretation; the recognizer can still act on
  them. The operator could not reproduce the episode after rebooting into stock or after
  returning to capsulad. This does not isolate a hardware, driver, environmental, or
  stack-dependent cause. If it recurs, capture raw input while hands-off before switching
  stacks or rebooting.

### Live raw touch plot

With the speaker already connected over ADB, run this on a computer with Tk-enabled Python:

```sh
python3 tools/fat-touch-plot.py -s <adb-serial>
```

The plot shows active kernel-reported contacts and a `SYN_DROPPED` count. It does not show
framework gesture decisions or record a trace. Leave the panel untouched to look for ghost
contacts; close the window when done. The reader opens the input node without grabbing it
and uses a temporary PID file on the speaker for cleanup. Run only one plot per speaker.
The default `/dev/input/event0` is the measured Capsule-14 node; verify the `hy46xx_ts` node
and pass `--node` if the device enumerates it differently.

## Physical microphone switch

Device-tree node: `/proc/device-tree/gpio-keys/mute`.

| Fact | Value | Level |
|---|---|---|
| Node name / label | `mute` / `mute` | probe |
| `linux,code` | `4` (`SW_MICROPHONE_INSERT`) | probe |
| `linux,input-type` | `5` (`EV_SW`) | probe |
| GPIO | phandle `0x1a`, pin `0x15` (21) | probe |
| Raw DT GPIO flags (third u32 of `gpios`) | `0` (active-high polarity field; not itself proof of physical mute) | probe |
| evdev capability | `EV_SW` only, `SW=0x10` (bit 4) | probe |
| EVIOCGSW (read-only, no grab) | raw `0x10` (bit 4 / `SW_MICROPHONE_INSERT` = 1) at probe time | probe (digital) |

**EV_SW handling (required).** Treat this as latched state, not a key. Read initial state with
`EVIOCGSW` before any event, and re-read after `SYN_DROPPED`, reconciling event order with
the re-read state. Repeated operator observations on Capsule-14 associate bit 4 = 0 with
physically muted and bit 4 = 1 with unmuted. This mapping is assumed for hardware-matched
Capsule-15 but not device-verified there. Unknown state, startup and disconnect fail
closed. Effective mute is physical mute OR the persisted software preference; mute
aborts active microphone streams and wakeword. These observations do not prove an
electrical microphone cut or end-to-end capture behavior.

**No known software-controlled output gate.** The Fat profile explicitly disables
the Mini GPIO output fallback (`MicEnableGPIO = 0`). On Fat, pin 21 is described
as a switch input; do not write `/sys/class/gpio/gpio21/value`. The switch silences
the stock `speex` source through PulseAudio mute; whether it also cuts the microphones
electrically remains unverified. See the
[verification record](../VERIFICATION.md#fat-capsula-jailbroken-stock-host-verified-hardware-gates-open).

The user observes a physical microphone switch instead of a software-controlled button; LED ring
and other non-input observations are in [fat-capsula-platform.md](fat-capsula-platform.md).

## User physical observations (input only)

Input-relevant observations only; LED/display/audio observations are in
[fat-capsula-platform.md](fat-capsula-platform.md).

- Full round touch panel (no segment display).
- Clockwise rotation increases volume, counter-clockwise decreases volume.
- Horizontal swipes skip tracks.
- Physical microphone switch instead of a software-controlled button.

These are operator observations, not an exhaustive gesture matrix.

## Backend considerations

- The evdev layer can reuse `ProbeEvdev` for `/dev/input/event*` and must preserve MT-B
  slot identities. Handle the switch through the latched EV_SW path above, not as
  `mic_toggle`; preserve the independent software preference and do not drive a GPIO.

## Where Mini assumptions cannot follow

1. **No five-key panel.** The Mini model assumes five discrete keys (north/east/
   south/west/centre) and infers gestures from ordered key edges with no coordinates.
   Fat has one switch plus a coordinate surface; the Mini gesture resolver's key-edge
   shadow cannot be reused verbatim. The coordinate recognizer still needs labelled-trace
   validation on-device.
2. **No physical centre key as gesture anchor.** The Mini's centre-gate and chain gestures
   depend on `center` (0x2c0/0x246). Fat has no such physical key: its full-capture centre
   is a provisional touchdown-region classification, not evidence of a discrete switch.
3. **Volume is not a tap.** On the Mini a volume edge is indistinguishable from a
   volume tap; on Fat, volume changes come from rotation, so a volume "tap" has no
   meaning. The no-deferral, immediate-action contract needs a new mapping.
4. **Orientation.** Apply the operator-observed normalized transform above; CW/CCW volume
   and horizontal skip behavior still require validation through the deployed recognizer.
5. **No segment display.** `display.segment.*` resources and the 4x7-segment map do
   not apply; only the IS31 array (and AW2013 indicator) are available.
6. **No `/dev/topleds`.** The Mini ring channel map and WS2812B driver path do not
   apply; use the separately observed Fat mapping.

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

- Confirm the assumed switch polarity and touch transform on Capsule-15.
- Touch active disc remains unmeasured.
- Multi-touch slot usage not exercised (5 slots available, 0..4); contact major units unverified.
- Whether the mute switch electrically cuts the microphone or only signals software.
- Multi-touch behavior and maximum simultaneous contacts.

```sh
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/bus/input/devices'
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/device-tree/model; tr "\0" " " < /proc/device-tree/compatible'
adb -s "$FAT_ADB_SERIAL" shell 'cd /proc/device-tree/i2c@ff050000/hy461x_ts@38; for f in *; do echo "== $f"; hexdump -C "$f"; done'
adb -s "$FAT_ADB_SERIAL" shell 'cd /proc/device-tree/gpio-keys/mute; for f in *; do echo "== $f"; hexdump -C "$f"; done'
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/bus/i2c/drivers/hy46xx_ts; ls /sys/devices/virtual/input/input0'
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/class/gpio; ls /sys/class/input'
```
