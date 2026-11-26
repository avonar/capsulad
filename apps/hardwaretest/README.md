# Hardware Test (`org.capsulad.hardwaretest`)

A foreground test app for Capsula hardware. It requests the segment display,
LED ring and full-panel touch capture when available. On Fat Capsula there is no
segment display; unavailable surfaces are logged as skips. The speaker is tested
independently without bypassing the microphone indicator. Raw touch contacts are
logged with their normalized IDs and coordinates.

| | |
|---|---|
| App ID | `org.capsulad.hardwaretest` |
| Runtime | `native` |
| Needs | Segment display, RGB LED ring, full-panel touch capture, speaker and microphone when available; capability-checked at launch |
| Package | `manifest.toml`, `bin/hardwaretest`, this guide |

Stop or cancel the app to release captures and audio. All visual checks use
normal framework presentations; this app does not access hardware directly.
On a no-display RGB device the visual run requires an available, unmuted public
audio state and a selected ring capture. It stops and releases the ring when
mute or a state-read failure is detected. The state is polled, so a brief race
between a physical switch change and release remains; this is not an atomic
indicator-priority guarantee. Use the separate observation mode for switch tests.

## What it does

1. **Segment display.** Shows `12:34`. For ten seconds the upper colon dot
   blinks once per second while the lower dot stays dark; for the next ten
   seconds the lower dot blinks twice per second while the upper dot stays dark.
   The two phases repeat. The colon phase is absolute, so showing a held-key
   digit does not restart the blink.
2. **Ring.** Runs a clockwise rainbow chase. Logical pixel 0 is the top
   reference and indices advance clockwise; on Mini and Fat its physical LED
   sits 15° clockwise from the top. The hue pattern takes two seconds per
   revolution. The ring is updated through the normal presentation and capture
   services, so the daemon's output loop remains the physical writer.
   On a device with an RGB ring but no four-digit display, startup first runs
   an operator check: logical pixels 0 through N-1 each show red, green, then
   blue for 300 ms per channel. On Fat, pixel 0 is at 12:30 and the sequence
   should advance clockwise. The log identifies each pixel and channel; the
   operator must judge the colors and orientation. This is not an automatic
   pass/fail measurement. Rings over 64 pixels skip this bounded check.
3. **Tone and microphone.** Three seconds after the chase starts (after the
   pixel check on devices without a display) the app opens the processed
   microphone endpoint and measures a short pre-tone floor. It then plays a
   soft 440 Hz tone at 20% of full scale (not a change to device master volume)
   for 800 ms while recording. If the tone is absent, the whole ring blinks red
   for three seconds and the chase resumes. If microphone capture cannot open,
   the speaker is tested independently without bypassing the microphone
   indicator. The test runs once per app run.
4. **Touch.** A `TOUCH_FULL_RAW` capture makes the four side keys and the centre
   test input, with the framework's volume, mute, media and assistant actions
   suppressed. While a key is held the display shows its number and the colon
   dots are dark:

   | Held key | Position | Display |
   |---|---|---|
   | `up` | north | `1` |
   | `right` | east | `2` |
   | `down` | south | `3` |
   | `left` | west | `4` |
   | `center` | centre | `5` |

   Releasing the key returns the display to `12:34` at the current colon phase.

   Without a digit display, after the pixel check, valid normalized coordinates
   produce a white highlight aligned with the finger, blended between adjacent
   physical LEDs (pixel 0 is at 12:30). The brightest adjacent LED is always
   white at 100%; halfway between LEDs both are at 100%. At the outer edge the
   rest of the ring is dark. Moving toward the centre progressively fills and
   brightens the background; the exact centre is entirely white at 100%.
   These percentages describe frame values before daemon brightness scaling,
   not measured light output. Radius is the distance from
   `(0.5, 0.5)` divided by `0.5`, capped at 1, so corners remain at edge
   brightness. Releasing returns to
   the chase. If multiple contacts are present the lowest contact ID is shown.
   A tone-failure flash takes precedence. Press and release logs retain normalized
   coordinates and validity; invalid coordinates do not produce feedback.

5. **Physical microphone mute (separate mode).** Stop the visual run, then set
   `capsulad-cli settings app org.capsulad.hardwaretest mute_observe=true`
   and start the app normally. This mode opens no test ring, touch or audio
   capture. Toggle the physical switch and compare the normal system indicator
   with the once-per-second public audio state logs (`muted` and `hardware`).
   These fields are system state, not an independent electrical switch
   measurement; unavailable state is logged. To return to the visual test,
   stop the run, set `mute_observe=false` with the same settings command and
   start again. The setting is persisted and read once at startup; further
   launch requests do not change the running mode. The app never changes mute
   or overrides the indicator.

## Run and stop

```sh
make hardwaretest
capsulad-cli app install build/apps/org.capsulad.hardwaretest-0.1.0.tar.gz
capsulad-cli app start org.capsulad.hardwaretest
```

The app stays in the foreground until it is stopped. `capsulad-cli app stop
<run-id>` (or stopping the run in the Web UI) cancels the run; the app then
blanks and closes both presentations, releases the captures and the input
subscription, and returns the configured clock and panel behaviour. Losing a
presentation or capture stream is treated as a terminal interruption rather
than continuing with invisible output. An interrupted pixel check has no result;
restart the app to repeat it. Visual, touch and mute results require operator
judgment; audio detection is logged separately.

## Build

```sh
sh apps/hardwaretest/build.sh
OUT=/tmp/hardwaretest sh apps/hardwaretest/build.sh
PACKAGE=0 sh apps/hardwaretest/build.sh
GOOS=linux GOARCH=arm64 CC=aarch64-linux-gnu-gcc sh apps/hardwaretest/build.sh
```

The native SDK is loaded by the launcher; it is never bundled into the
package. The device needs a matching `libcapsulad` and the rebuilt native
runtime that understands the `colonTop`/`colonBottom` segment fields.

## Verification

`go test ./...` in this directory covers the segment and ring schedules, the
bounded RGB sequence, coordinate markers and tone detector. These are
host-level assertions about values sent to the framework, not optical,
acoustic or electrical measurements.
Device proof levels remain the ones in `docs/VERIFICATION.md`.
