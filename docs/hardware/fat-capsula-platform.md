# Fat Capsula platform (RK3308 `evb-dmic-pdm-v13` stock probe)

Read-only stock-state evidence collected from one unit over USB ADB. The ADB
inventory labels the device `Nexus_4`/`occam`/`mako`; that alias is not trusted.
Device-tree, kernel and proc evidence identify it as a Rockchip RK3308
`evb-dmic-pdm-v13` board, not as a Capsula Mini rev 4. This document is a
**support/evidence note only**: it does not change the Mini capability matrix,
behavior contract or certification claims.

Proof levels used below: **probe** (kernel/device state), **backend inference**
(what a future backend would derive), **digital output** (captured stream), and
**unverified** (electrical/optical/behavior not measured).

## Support status for this unit (jailbroken stock firmware only)

Fat Capsula support is scoped to jailbroken stock firmware only. The exact
device-tree compatible `rockchip,rk3308-evb-dmic-pdm-v13` must be matched
before the generic `rockchip,rk3308` fallback; otherwise this board would be
misdetected as Capsula Mini `rockchip-stock`. The Mini fallback also reintroduces
Mini microphone GPIO 21 when `MicEnableGPIO <= 0` and may infer a segment
display from the AW2013 misc node, so Fat needs explicit absent-output and
absent-gate handling (no mic GPIO, no segment display, no `/dev/topleds`).

Current state:

- No capsulad binary, app package or `libcapsulad.so` has been loaded or
  executed on this unit; service start, app launch, audio and LED output remain
  unverified. Host-side and read-only evidence only.
- Reconciled limits: the platform does not advertise microphone or LED outputs,
  so framework privacy blocks supervised microphone capture, assistants and
  wakeword enrollment despite PulseAudio endpoints. Clock runs headless (no
  segment provider). Physical mute polarity is not inferred from the active-high
  GPIO field; with unknown polarity the effective state stays muted for both raw
  switch positions until verified, blocking capture/wakeword and the visual
  ring. Audio output remains and is host-tested only. DT logical assertion of
  `mute` EV_SW code 4 = mute; missing or unknown state fails closed. Marked
  positions and electrical gating remain unverified. Boards are explicitly
  refused on wrong stock or missing compatibility.
- No device writes, uploads, service stops, watchdog opens or credential
  collection were performed during probing or support work.
- Capsule-15 is reported by users as nearly identical but is not device-verified;
  it is hardware-match gated with no guessed variant mapping.
- No Alpine Linux path exists for Fat Capsula; stock firmware only.
- No version bump or published release is claimed for this support yet.
- Reusable pieces are limited to inert profile/shared backend helpers and
  public BlueZ/ALSA/PulseAudio routing conventions; vendor IPC reliance is not
  acceptable.

## Identity and ABI

| Fact | Value | Level |
|---|---|---|
| Device-tree model | `Rockchip RK3308 evb digital-pdm mic v13 board` | probe |
| Compatible | `rockchip,rk3308-evb-dmic-pdm-v13`, `rockchip,rk3308` | probe |
| SoC | Rockchip RK3308, 4x Cortex-A35, aarch64 (`CPU implementer 0x41`, arch 8) | probe |
| Kernel | Linux 4.4.167 SMP PREEMPT, Linaro GCC 6.3.1, built 2025-03-03 | probe |
| Userland | Buildroot 2022.11.1, glibc 2.33 (`/lib/libc-2.33.so`, loader `/lib/ld-linux-aarch64.so.1`) | probe |
| RAM | 241220 kB | probe |
| Storage | `/rom` SquashFS 33.5 M (100% full), `/data` ext2 80 M, tmpfs `/tmp` 117.8 M | probe |

**Product revision on stock firmware.** The vendor `devinfo` utility reports
the product revision in its `PLATFORM` field. The probed unit returned
`PLATFORM=Capsule-14`. Read only that field over ADB; the full output contains
other device identifiers:

```sh
adb -s "$FAT_ADB_SERIAL" shell 'devinfo | grep -xE "PLATFORM=Capsule-(14|15)"'
```

The `v13` in the device-tree compatible is not the product revision. A missing
or unrecognized `PLATFORM` value leaves the revision unknown; the probe has not
been repeated on a Capsule-15. The active Broadcom SDIO device (`02D0:A9BF`)
corroborates the Capsule-14 identification against the
[LibreCapsula revision table](https://librecapsula.org/devices/capsula/#модели-и-ревизии).

Capsule-14 and Capsule-15 are both RK3308 units per that third-party listing.
Capsule-14 uses Broadcom BCM43456 Wi-Fi/BT; Capsule-15 uses Realtek RTL8821CS.
This distinction supports leaving public BlueZ and WLAN device probes in charge
rather than hard-coding radio assumptions, and Capsule-15 radio/boot behavior
must be treated as unverified. The listing supports shared LEDs/HY461x on both
revisions but does not prove per-unit wiring.

**ABI observations, not loadability.** The unit is aarch64 with glibc 2.33 and the
same loader as the RK3308 stock profile (`Architecture.MaxGLIBC` 2.33). That makes
the same ELF ABI class plausible, but no capsulad binary, app package or
`libcapsulad.so` was loaded or executed on this unit. Service start, app launch,
audio and LED output remain unverified.

**Namespaces.** `/proc/self/ns` exposes `mnt` only on this unit. User, PID,
network and IPC namespace availability and seccomp behavior were not tested here;
those results are inferred from the Mini stock image and must be probed separately
before being claimed.

## Init, live layout and storage

Boot init is BusyBox `rcS` with script names matching the RK3308 stock image
(`S02mount-data.sh`, `S23overlayfs.sh`, `S50pulseaudio`,
`S97voice-agent.sh`, `S99sysmon.sh`, `S99btctl.sh`). Matching names and vendor
ownership do not make boot, overlay-pivot or detach semantics interchangeable;
those paths must be validated on this board before reuse. Partitions and mount
layout match the Mini stock image (`/rom` squashfs, `/data` ext2, overlay on
`/`).

Live Capsule-14 probes add: `/rom/S99btctl.sh` is an inert stub saying control
is held by `voice-agent`; `S99sysmon.sh` is the standard wrapper; `S59` disables
all LED triggers; there is no `S50mic-enable`; `/data` had 81648 KiB available.
Stock boot handoff must preserve rollback and one watchdog owner and must not
reuse Mini-only GPIO or IRQ assumptions.

Vendor IPC sockets present: `/tmp/stereoctl.sock`, `/tmp/okcall.sock`,
`/tmp/telemetry.sock`, plus `/tmp/tgclient` (22 MB). `/tmp/voice-assets` was
not observed in the bounded probe.

## Vendor services and watchdog ownership

Running vendor chain: `sysmon` -> `voice-agent -mode=master` plus
`voice-agent -mode=app -watchdog`, `stereoctl`, `okcall`, `telemetryd`, `btctl`,
`pulseaudio`, `avahi-daemon`, `dnsmasq`, `wpa_supplicant`, `bluetoothd`.

Watchdog ownership (process names and known flags only, via `/proc/*/fd`;
`/dev/watchdog` was not opened): held by `voice-agent` with `-mode=app
-watchdog` and by `btctl`. `/sys/class/watchdog` is absent, so `nowayout` and
disarm semantics are unmeasured on this kernel. No `WDIOC_GETTIMEOUT` value was
read. A future watchdog profile must not be validated by experimenting on the
currently armed timer on this unit; use a documented, safe test plan instead.

## Input

Detailed touch-panel and key evidence is owned by the sibling document:
[docs/hardware/fat-capsula-input.md](fat-capsula-input.md). Platform-level
observations kept here: the unit uses a coordinate-capable capacitive panel
(`hy46xx_ts`) plus `gpio-keys` exposing a `mute` EV_SW state (linux,code 4);
the user physically observes a switch. Polarity and electrical role are not
established. No microphone hardware-gate GPIO is exported in the observed sysfs
state; a physical switch may be wired elsewhere or unmeasured. Any
`MicEnableGPIO` value, gesture semantics or coordinate-availability claim must
be conditional on the sibling evidence and a measured probe, not on Mini
defaults.

## LEDs and display

Detailed LED and display evidence is owned by the sibling document:
[docs/hardware/fat-capsula-lights.md](fat-capsula-lights.md). Platform-level
observations kept here: `/dev/topleds` is absent, the SPI controller is disabled,
`/dev/led_multi_ctrl` exists, a separate AW2013 3-channel controller is
present, and no segment display is present. LED channel maps, gamma, pixel
counts and role assignments must be conditional on the sibling evidence and
measurement; the Mini ring map must not be copied.

## Audio

PulseAudio 16.1 topology (`/etc/pulse/device.pa`) is configuration, not
endpoint discovery, negotiation or digital-output proof:

- Playback: ALSA sink `playback` (48 kHz, s16, 2 ch), virtual sinks `alarm`,
  `ring`, `call`, `purr`, `master` (default), plus `snapcast` FIFO. An LADSPA
  sink `awsm_sink` sits between `alsa_playback` and the virtual sinks.
- Capture: `speex` (default, 16 kHz mono s16), `call_src`, `mics` (6 ch in PA
  config), `mics_loopback` (7 ch in PA config). ALSA `asound.conf` routes six
  microphones through `mics_loopback_gain` and exposes `loopback`, `speex_aec`,
  `athena`, `speex_preprocess`.

The framework capture contract remains the production 16 kHz mono S16LE `speex`
format; the 6-channel `mics` source is a PulseAudio configuration value, not
capsulad's capture format. No PCM was captured on this unit, so endpoint
negotiation, levels and route behavior remain unverified.

### Observed live discovery (one bounded read)

PulseAudio 16.1 reported `Default Sink: master` and `Default Source: speex`,
matching the configured defaults. Live `pactl list short` showed the configured
sinks and sources; observed sample specs were `master` virtual sink
`float32le 2ch 48000Hz` and `speex` source `s16le 1ch 16000Hz`. `mics` was
`RUNNING` while the remaining sources were `SUSPENDED`. ALSA cards were
`rockchip,rk3308-vad`, `rockchip,rk3308-pcm` and `Loopback`. These observed
sample specs are PulseAudio runtime values, not proof of the configured client
capture format or endpoint negotiation. This is device-state evidence only: it
confirms names, topology, observed sample specs and default routing, but not
endpoint negotiation, gain, levels or audio output.

## Bluetooth and Wi-Fi

- Bluetooth: BlueZ 5.65 (`/usr/libexec/bluetooth/bluetoothd`), adapter `hci0`
  (UART), discoverable/pairable timeouts 0, `AutoEnable=false`. Configuration
  conventions (`/etc/bluetooth/main.conf`) match the Mini stock image. Adapter
  address was observed but is redacted here.
- Wi-Fi: `wpa_supplicant` v2.10, config `/etc/wpa_supplicant.conf` with
  `ctrl_interface=/var/run/wpa_supplicant`, `update_config=1`, `ap_scan=1`. The
  allowlisted directive probe observed exactly those three directives. The file
  is 66 bytes; absence of `network=` blocks was not separately verified and
  would require a matched count command. No SSID or passphrase content was
  recorded.
- mDNS: Avahi, hostname derived from the serial (`Capsula-<serial>`).
- No secrets, full logs or sensitive network configuration were collected.

## Reuse and new-support recommendations

Reusable without claiming Mini parity: inert profile/shared backend helpers and
public BlueZ/ALSA/PulseAudio routing conventions. Not reusable as-is: the Mini
profile values, mic GPIO fallback, segment-display inference, boot/detach
semantics, LED maps or gesture model. Conditional new-support requirements:

1. A future profile is justified only after the sibling input and LED evidence
   is reviewed and its measured geometry is accepted.
2. Touch input, LED strategy, audio endpoint negotiation and watchdog
   `Nowayout` must be derived from measured evidence, not from Mini defaults.
3. Deployment/boot assumptions require validation of this board's init and
   free-space behavior; no deploy was attempted.

## Open gates

- No capsulad or app binary was run on this unit (ABI only).
- No LED frame was written; optical geometry and channel order unmeasured.
- No PCM was captured; audio levels unmeasured.
- No watchdog ioctl or disarm experiment was performed; `Nowayout` unmeasured.
- No gesture or touch coordinate behavior was validated with the deployed
  resolver.
- No Amlogic-style or Mini capability-matrix claim is made for this board.

## Probe provenance and scope

All evidence was read over USB ADB from this one unit. Commands were read-only and
left no persistent device state beyond the ADB session. Set
`FAT_ADB_SERIAL` in your shell to the redacted serial; do not paste the serial
into durable docs.

```
adb -s "$FAT_ADB_SERIAL" shell 'tr "\0" " " < /proc/device-tree/model; echo; tr "\0" " " < /proc/device-tree/compatible; echo'
adb -s "$FAT_ADB_SERIAL" shell 'uname -m; uname -r; sed -n "1,2p" /proc/version'
adb -s "$FAT_ADB_SERIAL" shell 'grep -E "/rom|/data|overlay" /proc/mounts; df -h /rom /data /tmp'
adb -s "$FAT_ADB_SERIAL" shell 'cat /proc/bus/input/devices'
adb -s "$FAT_ADB_SERIAL" shell 'ls /sys/class/leds | wc -l; ls -l /dev/led_multi_ctrl /dev/topleds 2>&1'
adb -s "$FAT_ADB_SERIAL" shell 'cat /etc/pulse/device.pa'
adb -s "$FAT_ADB_SERIAL" shell 'grep -E "^(ctrl_interface|update_config|ap_scan)=" /etc/wpa_supplicant.conf'
adb -s "$FAT_ADB_SERIAL" shell 'for p in /proc/[0-9]*; do if ls -l "$p/fd" 2>/dev/null | grep -q watchdog; then printf "%s: " "$(cat "$p/comm")"; tr "\0" " " < "$p/cmdline" | grep -oE -- "-mode=[a-z-]+|-watchdog" | tr "\n" " "; echo; fi; done'
adb -s "$FAT_ADB_SERIAL" shell 'ls -l /proc/self/ns'
```