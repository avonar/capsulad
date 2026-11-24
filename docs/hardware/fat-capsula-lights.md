# Fat Capsula lights: durable hardware evidence

Scope: evidence collected for future Fat Capsula support. This is a docs-only evidence record;
no runtime, profile, or API changes are made here. Commands were run read-only against an
authorized USB serial (referred to below as `$FAT_ADB_SERIAL`); the ADB-reported `Nexus_4`/`occam`/
`mako` alias is not trusted and is contradicted by the device itself. Evidence was gathered via
the authorized USB serial. A network ADB endpoint was present and was reconnected after the USB
device dropped; no device reads were intentionally performed against it.

Proof levels used below: `probe` (kernel/device state), `vendor` (stock vendor payload or FD),
`inference` (backend/reuse reasoning), `unverified` (not yet measured).

## Device identity (probe)

- RK3308, Buildroot 2022.11.1, kernel 4.4.167 aarch64; two LED controllers on I2C bus 2.


## User physical observations (separate from probe evidence)

- No segment display.
- Visually matching LED ring.
- Separate RGB top indicator.

## Stock-state / kernel / proc / config evidence (probe)

### LED controllers (device tree)

`/proc/device-tree/i2c@ff060000/` contains two LED controllers:

| Node | Compatible | Address | Children | Role (inference) |
|---|---|---|---|---|
| `led-controller@3c` | `issi,is31fl3236` | `0x3c` | `led@1` .. `led@36` (36 channels) | Candidate ring: 12/13-entry stock frames; channel grouping unverified |
| `led-controller@45` | `awinic,aw2013` | `0x45` | `led@37` .. `led@39` (3 channels) | Candidate top indicator; ABI/channel order unverified |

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
Both expose standard LED class devices. The physical roles of those channels are not verified.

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

Treat the ring and top indicator as separate candidate surfaces. Start with the public LED class
interface for both controllers. Consider the private AW2013 ioctl only if the public path cannot
meet confirmed requirements. Do not assume a shared frame, channel map, or writer.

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


## Backend inferences (not device proof)

1. **No Mini ring path.** The 36 IS31FL3236 channels are a ring candidate; the three AW2013
   channels are a top-indicator candidate. No Mini WS2812B interface is exposed.
2. **Keep geometry unverified.** Stock files encode 12- and 13-entry frames; neither proves a
   pixel count or the role of the thirteenth entry. Keep the existing dimension-driven RingFrame
   contract.
3. **No segment display.** No digit assets and no 30-channel IS31FL3236 segment controller;
   the `display.segment.front` surface from Mini is not applicable. A Fat Capsula backend should
   not instantiate the segment display app or colon handling.
4. **Top indicator is a candidate separate surface.** The AW2013 at `0x45` provides 3 channels
   and exposes `/dev/led_multi_ctrl`. It is a plausible RGB top indicator, but its animation ABI
   and channel order are unverified.
5. **Public LED class on both controllers.** Both arrays are exposed as public LED class
   devices. Prefer that path; a new channel map is still required before rendering.

## Unverified electrical / optical behavior

- Whether the 36 IS31FL3236 channels are grouped as 12 RGB pixels and, if so, the
  channel-to-pixel and R/G/B order.
- Physical ring order and zero pixel location (top?).
- Gamma/color curve of the IS31FL3236 path; vendor frames are 8-bit hex colors, but no
  photometric or electrical measurement was taken.
- Whether `/dev/led_multi_ctrl` on AW2013 accepts the same ioctl constants as Mini's
  `LEDS_MULTI_CTRL_IOCTL_GET_COUNT` / `LEDS_MULTI_CTRL_IOCTL_MULTI_SET`, and its reported
  count (expected 3).
- Top indicator channel order and color wiring.
- LED class trigger state after vendor boot animation; `S59disable_led_animation.sh` behavior
  on this unit was not exercised.
- Any optical output was not measured (no photometer, no camera capture in this evidence).

## Open gates

1. **Ring channel map.** Needs a Fat Capsula-specific calibration equivalent to Mini's
   `cmd/ledmap`, or static recovery from the vendor binary, before any ring rendering.
   Do not reuse Mini's `multiCtrlChannelMap` or WS2812B ring map.
2. **Top indicator ABI.** Confirm whether the AW2013 misc device uses the same ioctl numbers
   and record layout as Mini, or a different ABI. Static inspection of
   `/usr/bin/voice-agent` or driver source is preferred; opening the device is not required
   for this gate and was not done.
3. **Vendor asset mapping.** Interpret both 12- and 13-entry stock frames and determine whether
   the thirteenth entry targets the top indicator or another surface, using controlled LED class
   writes (read-back/visual) or vendor binary inspection.
4. **Output ownership.** Resolve whether the stock daemon or framework owns each LED surface before
   authorizing LED writes; do not suggest sharing or joint stock/framework writes.
5. **Optional AW2013 ioctl.** Confirm AW2013 misc-device ABI only if the public LED class path
   cannot deliver confirmed requirements.

## Administrative calibration (Fat only)

`capsulad-cli platform fatcal` sweeps public LED class channels `led1`..`led39`
one at a time (no assumed mapping) and reads `EV_SW` raw values via the public
`EVIOCGSW` ioctl. It requires an exact Fat stock board, exclusive output
ownership (refuses if `capsulad` or `voice-agent` is running; never stops them),
bounded brightness and duration, and blanks and disables triggers on cancellation or error (triggers are not restored to prior state).
Switch reads are read-only. See `docs/HARDWARE.md` and `docs/VERIFICATION.md`.
### Safe ownership procedure

There is no automated safe handoff on Fat today: the stock `voice-agent` and
`sysmon` own the LED node and the watchdog, and this tool never stops them or
the feeder. `S99btctl.sh stop` does not restore the vendor stack and leaves the
watchdog feeder running for its 5-minute handback window; `start` should be run
as soon as calibration finishes to avoid expiry and shared-hardware contention.
If the service is already stopped and the vendor stack is running, do not stop
anything further. Use `total` <= the feeder window. For LED calibration
exclusive ownership is required; for `-switch` (read-only EV_SW) it is not, and
that mode can run on stock without disrupting services.

## Reuse and public interface recommendations

- **Do not** reuse Mini's WS2812B path (`/dev/topleds`, `LEDS_WS2812B_IOCTL_MULTI_SET`,
  36-channel SPI map) for Fat Capsula; there is no such device.
- **Do not** reuse Mini's 30-channel IS31FL3236 segment map (`multiCtrlChannelMap`,
  colon channels 15/16, four 7-segment digits) or segment display surface.
- **Do not** assume Mini's ring channel map applies to the visually similar ring.
- **Prefer public Linux LED class first** for both arrays. Consider a private AW2013 ABI only
  if the public path cannot deliver confirmed requirements; the ABI is not a hard gate if the
  public path suffices.
- **Can reuse conceptually:** the LED class sysfs pattern (`/sys/class/leds/ledN`, `brightness`,
  `trigger=none` claim) and profile-driven geometry/config, with ring pixel count derived from
  verified dimensions rather than assumed.
- **Can reuse:** the dimension-driven `RingFrame`/ring rendering contract and gamma application,
  once a verified Fat Capsula channel map exists. Gamma is unknown for this unit.
- **Public interface:** keep any Fat Capsula backend behind the existing backend interface;
  expose only the same ring frame/brightness surfaces already used by Mini/Amlogic. Add a
  Fat Capsula profile only after channel-map verification; until then report LED support as
  `PARTIAL`/`UNVERIFIED`, mirroring Mini's unvalidated vendor paths.
- **Evidence hygiene:** preserve the separation between user observations, stock-state probe
  evidence, backend inferences, and unverified electrical/optical behavior in future updates.

All probes above are read-only: device tree, sysfs, procfs, `/dev` metadata, process FD
symlinks, and vendor asset files. No LED/GPIO writes, no char device opens, no process
signals, no settings changes, and no audio capture were performed. Device evidence was gathered
via the authorized USB serial `$FAT_ADB_SERIAL`; a network ADB endpoint was present and was
reconnected after the USB device dropped, but no device reads were intentionally performed
against it. No hardware writes or disruption were authorized or performed.
