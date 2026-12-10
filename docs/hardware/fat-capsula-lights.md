# Fat Capsula lights: durable hardware evidence

Scope: stock-state probe evidence and subsequent operator observations on one Capsule-14.
The original probes were read-only against an authorized USB serial (referred to below as
`$FAT_ADB_SERIAL`); the ADB-reported `Nexus_4`/`occam`/`mako` alias is not trusted.
A network ADB endpoint was present and was reconnected after the USB device dropped; the
original probes did not read through it. A later operator-led indicator sweep used that
endpoint after confirming the `rockchip,rk3308-evb-dmic-pdm-v13` compatible string.

Proof levels used below: `probe` (kernel/device state), `vendor` (stock vendor payload or FD),
`inference` (backend/reuse reasoning), `unverified` (not yet measured).

## Device identity (probe)

- RK3308, Buildroot 2022.11.1, kernel 4.4.167 aarch64; two LED controllers on I2C bus 2.


## User physical observations (separate from probe evidence)

- No segment display.
- Visually matching LED ring.
- Separate RGB top indicator.

Subsequent operator calibration identified `led1`–`led36` as twelve clockwise ring pixels,
each consecutive triplet ordered green, red, blue. The physical LED centers are offset exactly
15° clockwise from 12:00: pixel 0 is at 12:30, and 12:00 lies between pixels 11 and 0
(channels 7–9 and 10–12). Pixel 0 is channels 10–12 and subsequent pixels advance clockwise,
wrapping after 34–36 to 1–3. A direct LED-class sweep (brightness 0, 64 and 255 with
trigger `none`) showed the separate indicator as `led37` = red, `led38` = green and
`led39` = blue. Equal channel values appeared neutral white with a slight blue cast to the
operator. An earlier calibration had `led37`/`led38` reversed; the sweep contradicted it.
The ring driver writes only channels 1–36. The separate indicator is exposed as
`light.indicator.top`; the framework drives it red for microphone mute and follows the
boot ring introduction, and apps may present raw RGB to it. These are physical observations,
not photometric measurements or proof of framework driver output. The same mapping is assumed
for hardware-matched Capsule-15, but has not been device-verified there.

## Stock-state / kernel / proc / config evidence (probe)

### LED controllers (device tree)

`/proc/device-tree/i2c@ff060000/` contains two LED controllers:

| Node | Compatible | Address | Children | Role (inference) |
|---|---|---|---|---|
| `led-controller@3c` | `issi,is31fl3236` | `0x3c` | `led@1` .. `led@36` (36 channels) | Ring: twelve G/R/B triplets (operator observation) |
| `led-controller@45` | `awinic,aw2013` | `0x45` | `led@37` .. `led@39` (3 channels) | Separate R/G/B indicator (operator observation) |

`/proc/device-tree/spi@ff120000` is `status = disabled`; there is no WS2812B SPI chain and no
`/dev/topleds` node on this unit. This is a real platform difference from Capsula Mini, which
uses `/spi@ff120000/ws2812b@00` (`topleds`, 36 channels) plus `/dev/topleds`.

Reproducible probes:

```sh
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/device-tree/spi@ff120000/status; echo'
adb -s "$FAT_ADB_SERIAL" shell 'ls /proc/device-tree/i2c@ff060000/led-controller@3c | wc -l; ls /proc/device-tree/i2c@ff060000/led-controller@45'
adb -s "$FAT_ADB_SERIAL" shell 'tr "\0" " " < /proc/device-tree/i2c@ff060000/led-controller@3c/compatible; echo; tr "\0" " " < /proc/device-tree/i2c@ff060000/led-controller@45/compatible; echo'
```

### Linux LED class devices (probe)

`/sys/class/leds/` exposes `led1` .. `led39`:

- `led1` .. `led36`: `../../devices/platform/ff060000.i2c/i2c-2/2-003c/leds/ledN`,
  `max_brightness=255`, observed `trigger=default-on`, `brightness=96` (sample).
- `led37` .. `led39`: `../../devices/platform/ff060000.i2c/i2c-2/2-0045/leds/ledN`,
  `max_brightness=255`, observed `trigger=default-on`, `brightness=190` (sample).

This matches the two DT controllers: `is31fl32xx` binds `2-003c`; `aw2013_led` binds `2-0045`.
Their physical roles were established separately by the operator observations above.

Reproducible probe:

```sh
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/class/leds | head -3; ls /sys/class/leds | tail -3; ls /sys/class/leds | wc -l'
adb -s "$FAT_ADB_SERIAL" shell 'readlink /sys/class/leds/led1; readlink /sys/class/leds/led37'
```

### Char device (probe)

Only one LED char device exists:

- `/dev/led_multi_ctrl`: `crw------- root root 10,0`.
- Sysfs owner: `/sys/class/misc/led_multi_ctrl` -> `.../i2c-2/2-0045/misc/led_multi_ctrl`,
  driver `aw2013_led`, DT node `/i2c@ff060000/led-controller@45`.

No `/dev/topleds` or IS31FL3236 character device was observed. The AW2013 driver exposes the
misc node; whether its ioctl ABI or count matches the Mini interface was not probed.

The stock interface exposes separate kernel paths, but that does not prove userspace grouping:

- The 36 IS31FL3236 channels (`led1` through `led36`) each expose a sysfs `brightness` file.
- The three AW2013 channels (`led37` through `led39`) also expose LED class attributes.
  `voice-agent` holds the AW2013 misc node, but the FD does not prove exclusive access or an active write.

The active stock writers for these channels were not established. Resolve ownership before writing
frames; do not perform concurrent stock and framework writes. LED class availability alone does not
prove that writes succeed.

Treat the ring and top indicator as separate surfaces. The ring uses the public LED class
interface; the private AW2013 ioctl ABI remains unverified and no top output is exposed.

The framework opens the 36 `brightness` attributes once, after the ownership check, and rewrites
each in place with `pwrite` at offset 0 (`<value>\n`, as `echo` would). It writes a channel only
when its value differs from the one that channel last accepted, so an animated frame costs a few
writes instead of 36 open/write/close triples. That cache is dropped after any write error (the
failing descriptor is reopened on the next write), on close, and, once a second has elapsed, on
the next backend write — but only when a write is actually submitted. An animated stream
reasserts every channel each time a second has gone by since the last refresh, whereas an
unchanged or static frame that produces no write is not periodically repaired, so a value
changed by another writer persists until the next backend write. A successful frame still reports
its visibility from all 36 values. Host tests cover this against a fake sysfs tree; the vendor
kernel's handling of repeated `pwrite` on these attributes has not been observed on the unit.

Reproducible probes:

```sh
adb -s "$FAT_ADB_SERIAL" shell 'ls -l /dev/led_multi_ctrl /dev/topleds 2>&1'
adb -s "$FAT_ADB_SERIAL" shell 'readlink /sys/class/misc/led_multi_ctrl/device/driver; cat /sys/class/misc/led_multi_ctrl/device/uevent'
```

### Vendor process ownership (probe, no disruption)

Stock vendor stack is running (`voice-agent -mode=master`, `voice-agent -mode=app -watchdog`,
`sysmon`, `telemetryd`, `stereoctl`, `okcall`, `btctl`). FD inspection shows:

- `voice-agent` (app mode) holds `/dev/led_multi_ctrl` (FD 16) and `/dev/input/event0`,
  `/dev/input/event1`, `/dev/watchdog`.
- No process holds `/dev/topleds` (absent).
- The IS31FL3236 ring (`led1`..`led36`) is not held as a char device; whether `voice-agent`
  drives it through LED class sysfs or another path is unknown.

Ownership of both LED surfaces must be determined and resolved before frame writes. Do not
assume that either surface is safe to write while the vendor daemon runs.

Reproducible (read-only) FD probe:

```sh
adb -s "$FAT_ADB_SERIAL" shell 'for pid in $(pgrep -f voice-agent); do echo "PID $pid"; ls -l /proc/$pid/fd 2>/dev/null | grep -E "led|topled|event|watchdog"; done'
```

### Vendor LED assets (probe)

`/usr/share/voice-agent/led/` contained 53 JSON animation files. No `*_digits.json` files were
present in the observed listing. Host Python parsing found 45 files with 13 color entries per
frame and 8 files (`*_diodes.json` and stereo variants) with 12. `ready.json` and
`listening.json` both use 13. Fields observed were `colors` plus `duration` or `seconds`; no
`brightness` arrays appeared in any of the 53 files. This supports "no segment display" and a
12/13-entry stock animation frames; the 13th entry may or may not target the top indicator.
Reproducible host parsing (files pulled read-only with `adb -s "$FAT_ADB_SERIAL" pull`):

```sh
tmp=$(mktemp -d)
adb -s "$FAT_ADB_SERIAL" pull /usr/share/voice-agent/led "$tmp/led"
python3 - "$tmp/led" <<'PY'
import json, glob, os, sys
root = sys.argv[1]
for path in sorted(glob.glob(os.path.join(root, '*.json'))):
    frames = json.load(open(path))
    counts = {len(f.get('colors', [])) for f in frames if isinstance(f, dict)}
    keys = sorted({k for f in frames if isinstance(f, dict) for k in f})
    print(os.path.basename(path), len(frames), sorted(counts), keys)
PY
rm -rf "$tmp"
```

### Volume animation recovered from public stock firmware (static analysis)

The public [Capsule-14 44.90 OTA](https://vcfw.vkcdn.ru/Capsule-14/44.90)
has SHA-256 `b13af88714cfc114f2c6909c6e56a2ecbefc77d4fb857df0e78bacff0a44ad26`.
Its embedded `usr/bin/voice-agent` has SHA-256
`566e30bd0059428d5f46d6134ab538ea862f2b993ff525e8499b1304f8434209`.
`volume.json` and `volume_night.json` contain 360 frames at 16.6 ms intervals;
each frame has 13 RGB colors. `volume_mute.json` contains 51 frames. The day
palette moves from teal through green to orange; the night palette is purple.
Stock `FUN_0036b480` selects `floor(359 * percent / 100)` and routes zero to
the mute animation. The 13th color is not intrinsically the top indicator:
the channel table at `0xb06270` maps asset entry 8 to the separate AW2013
channels. Its remaining entry-to-logical-pixel mapping is 0–7 → 1–8,
9–12 → 10, 11, 0, 9, when combined with the operator's physical calibration.
In particular entry 12 targets channels 1–3, while entry 11 targets channels
10–12; the final table triplet is in channel order 1, 2, 3 rather than
the usual red/green swap. In stock day frame 3 (1%), entry 0 is the
strongest (`00/46/3c`); entry 12 is a dimmer companion (`00/13/10`).
Across later frames the leading fill advances through entries 1–11, including
entry 8, while entry 12 tracks entry 0. The operator observed the prior
framework mapping light channels 1–3 at low volume rather than 12:30. This
is separate physical feedback, not an optical capture of the stock effect.

For framework ring progress, entries 0–11 therefore map in order to calibrated
logical pixels 0–11 and entry 12 is omitted as the wrap companion. This
deliberately differs from the stock physical table: entry 8 contributes to
the ring instead of the separate indicator, which the framework's volume
overlay does not reproduce. The global hardware map is unchanged. The corrected effect still
needs a device check; this is not literal stock channel parity.

The assistant effects optionally read `ready.json`, `listening.json`,
`thinking_loop.json`, `speaking.json` and `speaking_error.json` from the stock
filesystem, never packaging them. Capsule-14 44.90 contains respectively 141,
100, 75, 101 and 101 frames; `speaking.json` uses per-frame `duration`, while
`ready`, `listening` and `thinking_loop` use absolute `seconds`. The recovered
channel table above applies (including the final red/green reversal), omitting
entry 8 because the assistant ring effect keeps the indicator free for mute,
boot and direct app output. The runtime
accepts bounded 13-color tables; a fully dark listening frame is replaced with
a dim teal safety frame, while other states retain their dark frames. The writer
samples each effect and loops it; for timestamped files its final hold is
extrapolated from the preceding interval. Stock looping, physical output,
gamma and optical parity are not established. Unsupported or missing assets
fall back independently to framework-generated effects.

The stock default volume-in, still and fade-out settings are 330, 270 and
730 ms respectively; the animated path, night-mode selection and overlap
behavior have not been measured on hardware. The framework loads the installed
day and mute assets once, without bundling vendor files, and omits the separate
top indicator. Missing or malformed stock assets do not provide a Fat volume
ring. Output arbitration uses a framework system capture, not concurrent writes
alongside the vendor process.

### Framework indicator path (host-verified; optical output not measured)

The framework exposes the three AW2013 channels as the capture-only resource
`light.indicator.top` (`RESOURCE_INDICATOR`); the backend claims the trigger and writes raw
RGB through the public LED class. Microphone mute opens a red system presentation,
the boot introduction mirrors the ring's blue-teal fade, the built-in Ring app can append
one logical pixel of its rendered effect, and app presentations use the normal routing
contract. Host tests cover the resource, frame conversion, routing, mute release, boot
envelope and Ring extension; the production writer was also exercised on Capsule-14 with
sysfs read-back. No deployed daemon or optical measurement of this path is recorded here.


## Backend considerations

1. **No Mini ring path.** Use the observed Fat-specific mapping above, not the Mini
   WS2812B interface or channel map.
2. **No segment display.** The `display.segment.front` surface from Mini is not applicable.
3. **Separate indicator.** The AW2013 exposes three LED class channels. Public LED-class
   brightness writes with trigger `none` drive red, green and blue on channels 37, 38 and 39;
   the private ioctl ABI is not needed for static output. The vendor's use of a possible
   thirteenth animation entry remains unverified.
4. **Public LED class on both controllers.** Both arrays are exposed as public LED class
   devices. During the indicator sweep no process held `/dev/led_multi_ctrl` while the
   framework ran. The vendor fallback path restores `voice-agent`, which must own the
   indicator again before any framework write.

## Unverified electrical / optical behavior

- The Capsule-14 operator tested the ring channels and layout; no calibrated optical
  measurement of framework output was recorded.
- Gamma/color curve of the IS31FL3236 path; vendor frames are 8-bit hex colors, but no
  photometric or electrical measurement was taken.
- Whether `/dev/led_multi_ctrl` on AW2013 accepts the same ioctl constants as Mini's
  `LEDS_MULTI_CTRL_IOCTL_GET_COUNT` / `LEDS_MULTI_CTRL_IOCTL_MULTI_SET`, and its reported
  count (expected 3). The public LED-class path worked, so the private ABI is not required
  for static output.
- The AW2013 private ioctl ABI, hardware blink/breathe patterns and the vendor animation
  mapping.
- LED class trigger state after vendor boot animation; the sweep observed and restored
  `none`, but `S59disable_led_animation.sh` behavior was not exercised.
- White balance at equal channel brightness: the operator saw neutral white with a slight
  blue cast; no photometric measurement exists.
- Any optical output was not measured (no photometer, no camera capture in this evidence).

## Open gates

1. **Ring output.** Verify the observed channel mapping through the deployed framework driver;
   do not reuse Mini's `multiCtrlChannelMap` or WS2812B ring map.
2. **Top indicator ABI (not blocking).** Public LED-class brightness writes worked with
   trigger `none`; the private AW2013 misc ABI remains unverified and is not needed unless a
   feature requires hardware blink/breathe patterns or the vendor frame format.
3. **Vendor asset mapping.** Channel order is now known (R/G/B). Interpret both 12- and
   13-entry stock frames and determine whether the thirteenth entry targets the top
   indicator or another surface, using controlled LED class writes (read-back/visual) or
   vendor binary inspection.
4. **Output ownership.** The framework-owned sweep found no process holding
   `/dev/led_multi_ctrl` and no write failures. The implemented backend scopes writes to the
   framework-owned period and the vendor fallback still restores the stock owner; do not
   share writes.
5. **Optional AW2013 ioctl (not needed).** The public LED class delivered the observed static
   colors. Revisit only if a requirement cannot be met through sysfs.

## Reuse and public interface recommendations

- **Do not** reuse Mini's WS2812B path (`/dev/topleds`, `LEDS_WS2812B_IOCTL_MULTI_SET`,
  36-channel SPI map) for Fat Capsula; there is no such device.
- **Do not** reuse Mini's 30-channel IS31FL3236 segment map (`multiCtrlChannelMap`,
  colon channels 15/16, four 7-segment digits) or segment display surface.
- **Do not** assume Mini's ring channel map applies to the visually similar ring.
- **Prefer public Linux LED class** for both arrays. Consider a private AW2013 ABI only
  if the public path cannot deliver confirmed requirements.
- **Can reuse:** the dimension-driven `RingFrame`/ring rendering contract. Gamma is unknown
  for this unit; operator observations do not establish driver or optical performance.
- **Evidence hygiene:** preserve the separation between user observations, stock-state probe
  evidence, backend inferences, and unverified electrical/optical behavior in future updates.

The original probes above were read-only: device tree, sysfs, procfs, `/dev` metadata, process
FD symlinks, and vendor asset files. No audio capture was performed during those probes.
The later operator observations are separate physical evidence, not proof of framework output,
resync behavior or driver timing; an operator reporting that the ring "works like before" is a
visual observation, not a validated resync or timing measurement.
