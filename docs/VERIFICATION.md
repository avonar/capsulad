# Verification

This page records what is verified, at which proof level, and what remains open. It is a
current capability record, not a change log: a behavior change updates the affected row at the
proof level actually observed. A passing test, simulator frame or backend call is not physical
output.

## Proof levels

| Level | Meaning | Proves | Does not prove |
|---|---|---|---|
| Internal state | Daemon-owned state, persisted values, supervisor records | Ownership, routing decisions, CAS results | That a backend or device acted |
| Backend submission | A write was formed and submitted to the backend | Encoding, channel mapping, frame content | That the hardware emitted anything |
| Digital output | The backend's actual output stream or captured samples | Timing, repetition, gain, channel content | Electrical or acoustic behavior |
| Electrical | Measured voltages, currents, bus signals | Driver and gate behavior | Sound or light as perceived |
| Acoustic / optical | Microphone or photometer measurement of the real device | Audible level, emitted light, gamma | Nothing beyond that measurement |

A gRPC send is asynchronous and is never an output acknowledgement. "The stream opened" is not
proof of sound; "the frame was written" is not proof of light.

## Capability matrix

The strongest evidence achieved per area. "Device" means a Capsula Mini rev 4 (RK3308 stock
image) was exercised; host-only and image-only evidence never closes a device gate.

| Area | Strongest evidence | Current limit | Authoritative detail |
|---|---|---|---|
| Platform, sandbox, boot | Device: previous stock hook; host: canonical service, dispatcher and deploy fixtures | New stock cold boot, vendor handback and overlay-wipe recovery open | [HARDWARE.md](HARDWARE.md#boot-service) |
| Legacy stock `/data/capsdemo` migration | Host: installer review and deploy fixtures for Rockchip Mini, Fat Capsula and Amlogic stock; Fat rollback fixture | On-device watchdog handover and rollback not exercised | [Installer guide](../installer/README.md#upgrading-datacapsdemo-on-stock-firmware) |
| CLI data directory discovery | Host CLI subprocess regression: symlinked invocation, explicit overrides, and staged-bundle fallback | ADB invocation on a speaker not exercised | [DEVELOPMENT.md](DEVELOPMENT.md#service-restart) |
| Hardware watchdog | Device: driver probe; host: supervisor decisions | A real stall- or crash-triggered reset is unobserved | [HARDWARE.md](HARDWARE.md#hardware-watchdog-ownership) |
| Segment display and LED ring | Device: digital frames; optical for "88:88" and ring orientation | Photometry, gamma and panel failure unmeasured | [HARDWARE.md](HARDWARE.md#displays-and-led-ring) |
| Ambient-light brightness | Device: stock curve and LED-class readback | Dark-room 5 % floor not photometered | [HARDWARE.md](HARDWARE.md#ambient-light-brightness) |
| Panel input and gestures | Device: evdev key shape and edge-ordered delivery; simulator/unit: gesture-recognition contract | Physical gesture feel, cross-device consistency, wakeword-device handoff; Mini single-edge physical swipe is indistinguishable from a lone key edge and must not be claimed as multi-contact recognition; full-capture circles/hold/sweep remain device confirmation gates | [HARDWARE.md](HARDWARE.md#touch-and-keys), [SPEAKER_BEHAVIOR.md](SPEAKER_BEHAVIOR.md#interaction-contract) |
| Microphone gate and mute | Device: electrical GPIO state plus digital capture | Acoustic isolation beyond the measured loop unmeasured | [HARDWARE.md](HARDWARE.md#microphone-gate-and-mute) |
| Audio routing and mixer | Device: digital output (`master.monitor`) | Acoustic level, the 60 dB taper and room response unmeasured | [HARDWARE.md](HARDWARE.md#audio), [SPEAKER_BEHAVIOR.md](SPEAKER_BEHAVIOR.md#interaction-contract) |
| Bluetooth, A2DP and AVRCP | Device: D-Bus state and one real source | Conformant SBC SEP acceptance, sustained listening, pre-daemon incoming connection, real AVRCP PDUs | [HARDWARE.md](HARDWARE.md#bluetooth) |
| mDNS / Avahi | Device: read-only status; host: responder fixture | Real write-time collision and post-restart resolution on the device | [HARDWARE.md](HARDWARE.md#mdns-and-avahi) |
| Web UI and HTTP API | Device: TLS/SPA/CA download/plaintext guidance; host: EN/RU browser switch and locale formatting | Real client CA import and physical output | [SPEAKER_BEHAVIOR.md](SPEAKER_BEHAVIOR.md#interaction-contract) |
| Wi-Fi control (CLI/API) | Device: station status through the new local HTTPS admin API; host: route, scope and certificate-pinning tests | Real association, setup AP, DHCP and portal behaviour | [SPEAKER_BEHAVIOR.md](SPEAKER_BEHAVIOR.md#interaction-contract) |
| MCP frontend | Host only | No third-party client, no device run, no maximum-size staged upload | [MCP.md](MCP.md#proof-level-and-limits) |
| Script hosts | Device: QuickJS run; MicroPython reached `APP_READY` | What a MicroPython app does after readiness on the unit | [app_development/manifest.md](app_development/manifest.md) |
| Personal wakewords | Device: native training and replay | Per-word acoustic acceptance, daily false-alarm rate, multi-word cadence on the RK3308 | [WAKEWORD.md](WAKEWORD.md#numerical-and-device-evidence) |
| Apps, packaging and deployment | Device: package install/replace, runs reaching `APP_READY` | Radio playback, real MQTT broker, install-while-stopped | [app_development/packaging-deployment.md](app_development/packaging-deployment.md) |
| AirPlay 2 receiver | Host only | No real sender, no acoustic output, no device run | [apps/airplay/README.md](../apps/airplay/README.md) |
| Networking SDK | Host only | Device DNS, trust store, LAN listeners and mDNS visibility | [app_development/network.md](app_development/network.md) |
| Amlogic A113X | Image and host only | No Amlogic unit probed | [HARDWARE.md](HARDWARE.md#amlogic-a113x-stock-buildroot-and-alpine-linux) |

## Verified on Capsula Mini rev 4

The unit is a Capsula Mini rev 4: RK3308, aarch64, glibc 2.33, kernel 4.4.167, running the
jailbroken stock Rockchip image. Generic device observations and their proof levels live in
[HARDWARE.md](HARDWARE.md); this section keeps only the integrated outcomes.

### Platform, sandbox and boot

- The previous stock build started from `/etc/init.d/S99btctl.sh`, including after `/data`
  overlay setup; its health gate returned 0. The replacement `S99capsulad.sh`/`S99sysmon.sh`
  path has not been cold-booted on the unit.
- In-place upgrade replaces the daemon by rename, restarts through the boot service and passes the
  health gate. A replaced binary exists only as a transient `.prev` during that window: it restores
  the same bytes if the restart or gate fails and is deleted once the deployment is accepted.
- Sandbox probe on the live unit: `/proc/self/ns` exposes only `mnt`; `unshare(CLONE_NEWUSER |
  CLONE_NEWNET)` returns `EINVAL`; `PR_SET_SECCOMP` returns `EINVAL`. The daemon reports
  `mode=mountns`.
- A native app under that sandbox ran as a distinct UID in a private mount namespace, mapped
  `/capsulad/lib` with ABI 1.0, reached `APP_READY`, and exited cleanly on stop.
- Replacing the optional assistant and native runtime while the daemon was stopped through the boot
  service preserved the settings revision and user choices; the expected runs reported
  `APP_READY`.

### Display, ring and brightness

- Channel counts and both channel maps match the device tree and render correctly on hardware: the
  clock face is correct, ring travel is clockwise, and RGB order is correct. The operator reports
  that physical pixel 0 on both Mini and Fat is centered at 12:30, exactly 15° clockwise from
  12:00, which lies between pixels 11 and 0. This position report is not a new electrical or
  optical test; a logical top reference is distinct from the LED center. All 30 segment channels
  lit produce "88:88" (optical). The maps are in
  [HARDWARE.md](HARDWARE.md#displays-and-led-ring).
- The clock wrote a real segment frame; the ring's active window outside the current local time
  produced its explicit all-zero baseline frame, and a bounded window opened and closed the
  animation on the target binary (digital frames, not photometry).
- The stock ambient-light curve and the framework's 5 % auto floor were confirmed by LED-class
  brightness readback within one LSB; emitted light and gamma were not measured.

### Panel input

- The Mini's only evdev node is `gpio-keys`; all five keys produce events on hardware with no
  coordinate capability. Raw `/dev/input/event0` captures show one press + SYN + release + SYN per
  full-panel swipe; the key and edge mapping is in [HARDWARE.md](HARDWARE.md#touch-and-keys).
- The deployed resolver delivered a centre tap followed by a volume edge 79 ms later as
  `swipe_right` (`tier=centre`, `press_gap=79ms`, `window=700ms`) and sent
  `BLUETOOTH_MEDIA_NEXT`; a 114 ms centre→`volume_down` pair sent `BLUETOOTH_MEDIA_PREVIOUS`.
  Both volume releases were consumed by the gestures. Plain volume taps resolved as `tier=keys`
  on the press edge with no deferral, and opposite volume edges 1.5–3.3 s apart stayed steps.
- The pad reports one key at a time, so a centre and an edge never overlap; the released-centre
  window is the usable form. A physical swipe reported as a single key pair is indistinguishable
  from a tap. Recognition of a full-panel crossing, full-capture circles and the 700 ms hold
  summon remains open; these earlier uncaptured observations do not verify partial-capture buffering.

### Microphone gate and privacy indication

- GPIO 21 and the PulseAudio source mute follow the setting, and the gate cuts analog audio
  (electrical gate plus digital capture; measured levels are in
  [HARDWARE.md](HARDWARE.md#microphone-gate-and-mute)).
- Microphone capture requires both a selected visible non-blank presentation and an audible cue
  the mixer consumed; the visible-indication watchdog ended a capture 5 s after the last
  qualifying indication in a scripted hardware run.
- Continuous withholding and per-chunk re-evaluation of both indication halves are covered by unit
  tests on the host, not by a separate physical run.

### Audio mixer and volume

- A 1 kHz tone from an app reached `master.monitor`; a conversation ducked it to 0.25× with about a
  150 ms fade (digital output).
- The non-Fat master taper is host-pinned: exact silence at 0 and unity at 1, 5 % → −57 dB,
  50 % → −30 dB, equal dB steps per position step; full-scale S16 and hot F32 through the real mix
  loop stay at or below the canonical gain, and the limiter holds the bus below 0.95 FS. Fat uses
  the separately recovered stock PulseAudio curve; the above taper values do not apply there.
  These are digital-output measurements; perceived loudness is unmeasured.
- The playback queue bound is host-tested with controlled mixer ticks: each stream holds at most
  750 ms (or 1 MiB) of input, writers block beyond it, a longer write is admitted piecewise, a
  half-close drains every queued frame, and an abort discards the queue and unblocks writers and
  control callers. Not yet observed on the unit.
- Allocation guards (host): the mixer tick with three streams playing (44.1 kHz, 48 kHz float,
  24 kHz ducked) allocates nothing; a capture chunk allocates one block for its raw and processed
  PCM, plus one event per app capture. Device heap behaviour under these paths is not measured.
- The polyphase resampler is host-measured against the previous linear interpolation on sine
  tones (44.1 kHz input: 10 kHz droop −1.5 dB → 0.0 dB, images −20 dBc → −81 dBc; 96 kHz input:
  a 30 kHz tone aliased at 0 dB → −73 dB), is bit-identical across write/pull splits and has
  unity DC gain. Its CPU cost on the RK3308 is an estimate from host timing, not a device
  measurement, and no listening test was made.
- The PulseAudio sink pin and the fallback's cube-root compensation are host-tested; the real sink
  state and per-stream sink-input volume on the unit remain open (see [Open gates](#open-gates)).

### Speaker output and interaction

Observed on the rev 4 hardware; these are integrated device outcomes, not host or simulator runs.

| Scenario | Device-observed outcome |
|---|---|
| Countdown | Driver frames carried 12 → 1 orange ring pixels in the contract's extinguishing order. |
| Completion and repetition | Segment masks `[63 63 63 63]` (00:00); the alert stayed active past ten seconds and opened eight clock playback streams in the trace. |
| Jingle digital output | `master.monitor` carried three repeated three-beep groups; the half second after dismissal was all-zero PCM. Mixer output, not acoustic loudness. |
| Physical dismissal | A one-second circle-key press dismissed the alert, stopped clock audio and did not summon the assistant. |
| Cancellation and stopwatch | Cancelling a countdown released the ring; stopwatch start/pause/resume/reset preserved the expected elapsed-time transitions. |
| Assistant lifecycle | Summon and hold-to-talk used the real play/pause-key path; the summon opened real microphone capture, and completed turns left no assistant audio streams or ring ownership. |
| Volume | A physical tap raised the level once and did not repeat after release; the original level was restored. |
| Brightness submission | Ring-driver writes carried global levels 0.25 and 0.8 during mute indication; the original level was restored. |
| Final output | A no-owner ring write contained twelve all-zero RGB pixels, not merely a routing-release message. |
| Restart and restoration | A normal service restart retained provider selections and settings, the assistant ready, and no active app audio; the kernel boot ID was unchanged. |

### Bluetooth

- Adapter power, incoming-connections and discoverable policy operate over BlueZ D-Bus plus the
  Linux management socket on the live adapter; the policy settings persist.
- A real laptop source accepted Play and Next and changed playback state; a speaker-side master
  change wrote the transport's absolute-volume register. A source that has not reported absolute
  volume yet is reported as such (`ErrNoAbsoluteVolume`, one Warn per session) instead of the write
  silently failing.
- The native A2DP SBC sink endpoint was registered and reported ready at daemon start, and the
  registration is verified before the adapter is made connectable. A hardware A2DP transport was
  created, but acceptance of the current conformant four-octet SBC capability IE by a peer is not
  proven.
- Connect plays three completed blue fade-in/out ring pulses and shows lowercase `bt` on the two
  rightmost segment cells for 2 s; disconnect plays exactly one pulse and no glyph, over the
  selected baseline. The connection cue has simulator digital-output evidence but no unit listening
  check.
- With the PulseAudio fallback, source latency settled at **57–111 ms** (target 68 ms) and the
  loopback rate at **44.10–44.13 kHz**. Moving the Bluetooth UART IRQ to CPU3 removed the
  `hci_uart` `Unexpected start frame` errors observed while it shared CPU0 with the daemon and
  wakeword inference.

### Discovery and Web UI

- Avahi on the unit reported `RUNNING`, `GetHostName=capsula` and
  `GetHostNameFqdn=capsula.local`; `avahi-resolve capsula.local` resolved to the unit, and startup
  logged the advertisement with no redundant-operation warning.
- The unit's Web UI is reachable over the LAN: `/healthz` 200, `/` serves the embedded SPA, served
  asset hashes equal the local build, and `/api/status` returns 401 without a session.
- The daemon and CLI were replaced in place over ADB; the boot hook restarted the stack, the
  health gate returned 0, and the served SPA asset contains both the English (United Kingdom) and
  Russian catalogues. The production SPA uses the runtime-only vue-i18n build with JSON
  catalogues precompiled at build time; the login page and the EN→RU switch render under the
  daemon's `script-src 'self'` CSP with no console or `unsafe-eval` violation. `npm run build`
  fails if the bundle contains `new Function` or `eval`. A plain-HTTP request to the HTTPS
  listener returns the guidance page (sign in, then download the CA from Access) instead of
  `net/http`'s bare TLS error.
- `capsulad-cli -json wifi status` on the unit returned `state=connected`, the station SSID and
  IP through the new local HTTPS admin API. The CLI minted a temporary operator key, retried the
  daemon's credential reload, and revoked it; a status-scoped key fetched `/api/ca.pem` with
  `Content-Disposition: attachment; filename="capsulad-ca.crt"` and the same self-signed
  certificate used for TLS.
- A browser run against a real simulator daemon observed the host-name default, normalized save
  (`Living-Room` → `living-room`), persistence across a restart, invalid-label rejection with the
  prior value retained, the simulator's unsupported-mDNS status with no false advertisement, and
  the **Restart** label on Clock, Ring and Diagnostics.
- A production-UI browser run against a successful responder fixture made zero `SetHostName` calls
  for startup, GET and a same-name save, one for a real change; a collision stayed visible with no
  advertised claim and restoring the label recovered. This is fixture-backed browser evidence, not
  device proof.

### Script hosts, wakewords and resources

- `ListRuntimes` on the unit returned `quickjs-ng 0.18.0` and `micropython 1.29.0-preview` with
  shared ABI 1.0 from `/data/capsdemo/lib`. A QuickJS package ran `APP_READY` under `mountns`,
  answered an invocation, and exited 143 on Stop with no orphan host. MicroPython apps reached
  `APP_READY`; their behavior after readiness remains a gate.
- Native wakeword training completed on the device and a device A35 replay of the installed artifact
  passed the runtime two-score and cooldown policy. That is installation evidence, not an accuracy
  benchmark; the measurements are in [WAKEWORD.md](WAKEWORD.md#numerical-and-device-evidence).
- A sampled idle state reported 72 % CPU idle, daemon RSS 77 MiB, assistant 8.9 MiB and 17.8 MiB
  free on `/data`. The daemon log is capped at 500 KiB with older logs rotating to
  `/tmp/capsulad-logs` up to 2 MiB; wakeword recording and training refuse below 2 MiB free.
  Since then the daemon writes only `ERROR` records to that file by default
  (`-log-errors-to-disk`; `false` writes no file), each with up to 20 preceding records under a
  4 KiB-per-error and 4 KiB-per-minute context budget (`-log-error-context`), and keeps the full
  log in memory; that change is verified by host unit tests and one simulator run only, not yet
  observed on the device. The watchdog's one-shot `fsync` before a reset is host-tested for
  ordering only; whether it reaches NAND before the timer fires is unmeasured.

## Verified only on the simulator or host

No line here is a device result. Host tests exercise the real framework code, fake backends,
loopback transports and fixtures; they prove decisions and digital content, not Linux sandboxing,
physical timing, brightness/gamma, recognition accuracy or peer-device behavior.

- Log bus (host unit tests with controlled clocks and barriers only, not measured on the device):
  the 6000-record ring appends in O(1) once full (about 0.2 µs per record on the host against
  0.1-0.2 ms with the old shift); file writes run on one writer outside the bus lock, in ring
  order, behind a bounded queue whose overflow is counted in the file; per-run app output
  limiting (burst 200, 20 lines/s, summaries) keeps a 10,000-line/s app within its budget without
  evicting framework records or blocking the app's pipe; identical consecutive records collapse
  into exact `last message repeated N times` counts, flushed on Close; a slow `WatchLogs` reader
  is told how many records it lost.
- Clean shutdown of the built-in clock and ring (host daemon test and one simulator SIGTERM run):
  their loopback streams ending because the daemon context was cancelled no longer count as stream
  failures, so both runs end with EXITED "stopped" terminal events, no recovery is scheduled and
  `capsulad.log` stays empty; before the fix every stop wrote four false `ERROR` lines. A stream
  the server ends while the run is still wanted is still logged as `ERROR` and recovered.
- The complete virtual backend covers segment display, RGB ring, contacts, keys and audio. The Go
  suites run with `-race` for the root module and the nested modules; the harness pinning and
  focused entry points are in [DEVELOPMENT.md](DEVELOPMENT.md#tests).
- The terminal installer (`installer/`, a separate host module) has host tests for the release
  manifest/fetch/hash path, ADB/SSH transports, streamed backup validation, deploy ordering,
  credentials-before-launch, identity continuity, secret stdin handling and terminal-text
  sanitisation. A read-only run against the unit detected the platform, streamed and validated a
  1.8 MiB / 256-entry vendor backup, and reported the stock data-partition shortfall honestly. A
  complete install through the TUI has not been performed; the daemon/CLI on the unit were
  deployed with `capsulad-cli deploy`. The unit's trimmed stock BusyBox has no `id`/`whoami`;
  the staging root check therefore reads the effective uid from `/proc/self/status` and was
  exercised under an Alpine 3.24 BusyBox 1.37 container with `id` removed from `PATH`.
- Installer host tests cover a package rejection reported through stock ADB's merged stdout
  and confirm the reason reaches the log and wraps in the completion summary. A read-only check
  on Rockchip Mini found OpenCapsula 0.1.0 running as the selected assistant with a verified
  0.2.0 archive already staged; replacement was not attempted.
- A read-only network ADB backup on a stock Rockchip Mini with BusyBox 1.35
  produced a validated 345-entry archive over the raw PTY fallback. BusyBox
  reported two nonfatal socket warnings; keeping diagnostics off the tar stream
  prevented header corruption. No deployment was attempted in this check.
- `make installer-artifacts PLATFORM=rockchip-stock` on macOS finished the GNU core
  build and Docker accepted the AirPlay build platform. The bounded check stopped
  during AirPlay's dependency download; final offline artifact staging was not verified.
- A browser run against a simulator daemon verified the EN/RU language switch, locale-sensitive
  dates and numbers, and the Access page's certificate and CA download controls. The CDP harness
  cancels browser downloads, so the download endpoint, filename header and button were verified
  rather than a saved client-side file.
- Audio, input, routing, settings, Bluetooth, discovery, wakeword, both assistant modules and the
  daemon integration scenarios are race-covered. They pin timer persistence, countdown geometry and
  preemption, stopwatch arbitration, backend blanking, static-frame brightness, visible-indication
  rejection, cancelled versus finite playback, held input and activation IDs, assistant dismissal,
  restart after a lost framework connection, endpointer regressions, mute/OSD generations, timezone
  preservation and Bluetooth overflow recovery.
- The mixer contract is pinned: full-scale S16 and hot `PCM_F32LE` stay at or below the master, one
  app's ceiling survives extra streams, its fifth stream is `RESOURCE_EXHAUSTED`, the limiter holds
  the bus below 0.95 FS, the sink pin runs against a scripted `pactl`, and an architecture test
  rejects `WritePCM(` outside `mixLoop`.
- Settings write-behind (host, controlled clock, `-race`): a 40-step volume ramp is accepted at
  every step and written twice (one mid-ramp window, one final); an unchanged level writes nothing
  but still advances the revision; Close flushes; a failed deferred write is retried and
  converges; a synchronous commit carries the pending volume and a superseded timer cannot write;
  a reopen without Close loses only the pending volume; readers and volume steps proceed while a
  test-injected write is blocked on a barrier; `UserStore.View` makes 0 allocations. The UBIFS
  fsync cost and a physical key ramp's write count are not measured on the unit.
- Bluetooth coverage includes the four-octet SBC capability IE, the pure object-tree session
  assertion with one profile request per connection, the two-minute request window, the
  acquired-transport volume target, `ErrNoAbsoluteVolume` once per session, toggle direction from a
  stale `MediaPlayer1.Status` and from the two-second command memory, the centre-gated and 400 ms
  full-panel gestures, the framework Bluetooth provider with and without a playing source, and the
  echo-suppressed display mirror.
- Wake-word training in a separate child process (host only, macOS arm64): the real trainer run in
  the child under the board's training envelope and in-process on a synthetic fixture produced a
  byte-identical artifact (host child peak RSS about 47 MB on that small corpus; not a device
  figure); a fast refusal is structurally identical on both paths; the job round-trips PCM and
  options exactly and the child gets an empty environment; request cancellation, daemon shutdown
  and the daemon timeout kill and reap the child, install nothing and remove its directory; a
  self-SIGKILLed, panicking, silent, garbage-writing or wrong-run child and a foreign or mismatched
  artifact end as `internal` failures; the RPC handler streams the child's progress and installs
  its exact bytes. Linux-only parts (`PR_SET_PDEATHSIG`, per-thread nice/`SCHED_BATCH`,
  `oom_score_adj`, `/proc/self/exe`) are cross-compiled, not executed; daemon/child memory and
  training time on the RK3308 are open (see [WAKEWORD.md](WAKEWORD.md#training-process)).
- The SBC decoder is pinned by a golden corpus recorded from the original implementation (every
  mode, block count, subband count, allocation method and rate at valid bitpools including the
  edges, truncated prefixes and garbage), one allocation per decoded packet, and a caller-owned
  result. Over-budget bitpools (the former infinite loop, including misaligned cuts of the capture)
  fail promptly, and the bit allocation terminates even with validation bypassed. A2DP payload
  reassembly is covered with synthetic streams only (2, 3, 5 and 7 fragments, a lost middle
  fragment, a duplicated start, an interleaved whole-frame packet, truncated and overlong
  fragments, sequence wrap): reassembled frames decode bit-identically to the unfragmented stream
  and a damaged frame is dropped without changing its neighbours. No source has yet been observed
  fragmenting on the device. Four-subband decoding is compared with FFmpeg's decoder on FFmpeg-encoded
  vectors (joint, stereo, mono; 4/8/12/16 blocks; 16/32/44.1/48 kHz) and on synthetic frames (SNR,
  dual channel, bitpool 2): max 4 LSB and RMS 1.08 LSB, against max 6 LSB and RMS 1.60 LSB for the
  8-subband path on the same kind of vectors. No source has been observed choosing 4 subbands on the
  device. The A2DP reader
  is covered on host socket pairs only: it parks on the runtime poller, `stop` ends it promptly,
  transport EOF still stops the stream, an owner's close does not make the reader stop on its own,
  a superseded stream's self-stop releases only its own transport handle and leaves the newer stream
  installed, PCM decoded after a stop opens no new mixer stream, a decode-path panic becomes one log
  line and a normal stop, and an unpolled descriptor falls back to a reusable 10 ms timer. Readiness
  wake-ups on the real L2CAP transport are not yet observed on the device.
- A2DP pause/resume is covered at host level against a fake BlueZ transport model (one owner per
  transport object, Acquire refused while owned, a suspend that drops the owner without hanging up
  the socket, a reconfiguration that replaces the object path), with a running simulator daemon:
  a suspend ends the stream (queued audio drains, the handle is released once, the descriptor is
  closed and its reader ends); a start on a new transport path, or on the same path, is acquired
  and decoded SBC reaches the simulator output again with fresh receipt evidence; a suspend the
  watcher never saw is converged from the following pending transport; a stale pending event for
  the transport still owned keeps the stream; two pause/resume cycles leave exactly one stream,
  one reader and no unreleased handle; and a shutdown during a transport swap releases both
  handles. The manager publishes the transition to "no usable transport" as well as to a new one,
  and packet receipts count as playback evidence only while the owned transport is present and
  `active`, so a replaced or suspended transport falls back to `MediaPlayer1.Status`. How the
  stock BlueZ on the device numbers transports across a source's suspend/start (same object or a
  new one) and whether a suspended transport's descriptor ever reports hangup are not observed.
- Paused Now Playing rows are covered at host level only. `internal/bluetooth` pins the
  per-connection latch over BlueZ object trees (a phone that connects already paused with a track is
  not resumable; AVRCP `playing` or an active transport latches it; `paused` and seek states stay
  resumable, `stopped`/`error`, lost metadata and a disconnect do not; a reconnect starts unlatched;
  command memory never latches) and that a remembered Play is confirmed by the peer's status. A
  running simulator daemon with the fake A2DP transport model drives the Web UI's exact
  `BluetoothMediaService.Command` calls over the socket: playing row, Pause (the phone suspends) →
  `observed_paused` with title, artist, position and duration kept and the change published on
  `WatchState`; Play → one AVRCP play sent and the row still paused until the phone acts; the phone
  resumes on a reconfigured transport → acquired once, decoded audio on the simulator output,
  `observed_playing`; two round trips leave one stream and no double release; a Play the phone
  ignores leaves the row paused with no stream; a disconnect while paused removes it. The Web UI
  package proves the projection against a fake framework: the paused Bluetooth row with Play, the
  BLUETOOTH_MEDIA_PLAY command, the live flip to playing, no row for an idle connected phone,
  application rows for playing/buffering/paused-with-Play but not stopped or paused-without-Play,
  provider order equal to the circle key's priority, and the MCP assistant overview carrying
  `PLAYBACK_PAUSED`. The SPA's pending-Play rule is a Node unit test; the rendered card, its
  spinner and the 10 s fallback toast are not observed in a browser.
- Multi-word detection is covered at the model store (import, per-word enablement and binding), the
  ensemble (single-model score parity, deterministic arbitration, one global cooldown) and delivery
  (a bound app, no rerouting when it is unready).
- Runner context resets are pinned at host level: each engine reset corresponds to an observed
  discard event (capture gap, invalid frame, gate or mute/enablement transition after the runner
  started, activation), so a runner started after enablement scores its first window without a
  reset and the earliest detection after start and after unmute lands on the same hop.
- A word compiled into the daemon is seeded byte-identically into a fresh model store, advertised
  live and unbound, refused when the store already exists, suppressed by an explicit `wakewords`
  list or a legacy artifact, and not resurrected after deletion and restart. These are host tests;
  no device run of the bundled artifact has been recorded.
- Live package install, replace and remove through the daemon, and the browser Apps page, are
  exercised on the simulator/host, including the running-app refusal and the stopped-daemon
  on-disk fallback. Device installation is recorded above with its own proof level.
- The frontend node tests, Vite production build, embedded daemon build, Linux arm64 crossbuild,
  Web UI race tests and wakeword history/cancellation tests pass. A native browser through a
  loopback HTTP→TLS proxy exercised the 390 px and 849 px surfaces (login, live settings with
  unsaved-edit preservation, timezone search, app settings document, API keys, password change,
  certificate download, diagnostics pause/resume).
- The shipped app packages have their own host suites via `make test-apps`: the Simon contract
  suite drives the real `main.js` in a fake QuickJS host, the PA suite exercises the real
  `main.py` WAV parser and protobuf helpers under CPython, and the Internet Radio and Home
  Assistant bridge suites are nested Go modules. App-package installation and runs on the unit are
  recorded separately above with their own proof level.
- The Simon contract suite now covers the full `1000 ms` first and subsequent turn pauses, ignored
  gameplay input during those pauses, and the normal-exit `good` then `bye` announcement with
  `500 ms` slots and clean teardown under preemption. Host-only deterministic proof:
  `node --test apps/simon/test/*.test.mjs` (43 tests, 0 failures).
- Simon real-host proof (isolated Mach-O simulator, read-only): first sequence logged at
  `+1.004 s` after ready; a centre hold of `1019 ms` produced `exit reason=centre held 1019ms`,
  the speaker stream closed before teardown, and captures/presentations released with exit code 0.
  Host-only; no acoustic/optical measurement.
- Soundboard host proof: `node --test apps/soundboard/test/*.test.mjs` (15/15) under a fake
  QuickJS host, plus a built real QuickJS host with simulator probe using a 128-byte-offset/
  320-byte PCM `Uint8Array` subview that received actual `PCM_S16LE`/48 kHz stereo Playback
  started and then `STREAM_CLOSED`/playback finished after half-close. This is SDK/daemon
  lifecycle proof only; it does not measure nonzero sink samples or physical/acoustic trigger
  latency. Restart-host evidence is held pending browser CSRF verification.
- Soundboard actual integration (rebuilt host): configured 100 ms WAV, centre injected via dev-admin;
  app log `playing BEEP ... bytes=3200 ms=100`, playback opened at `S16LE/16 kHz/mono` and closed via
  successful drain. Host lifecycle evidence only.
- Mini partial-capture regression: a standalone centre tap is delivered before
  the former 700 ms gesture deadline; quick swipes still suppress their key
  edges. The new release-to-resolution window is 250 ms. This is host input
  delivery evidence, not a measured physical press-to-audio delay.
- Browser proof (host simulator, signed-in embedded Settings): restart modal Cancel issued 0 POSTs;
  Confirm transmitted an authenticated POST and displayed the daemon's unmanaged-install rejection
  (HTTP 400). No actual device restart was exercised.
- A signed-in browser against the rebuilt simulator showed **Official apps** inside **Install an app**,
  left file and URL installation accessible, and reported the simulator as unsupported. The
  **Core update** card loaded idle status; an explicit check showed the managed-board refusal
  (HTTP 400). Successful catalog install and version/digest/health rejection paths use controlled
  host fixtures, not a GitHub update applied to a speaker.
- Stock installer and bundle fixtures exercised the paired `S99capsulad.sh` service and
  `S99sysmon.sh` dispatcher and confirmed that standard stock deployment leaves the vendor
  `S99btctl.sh` in place. Rockchip Mini migration fixtures covered moving persistent state,
  restoring the stock Bluetooth hook, preserving feeder-path access during cutover and rollback,
  and restarting the old layout when the new service is rejected. The installer flow fixture
  checked credential lookup before and after the move and refused an unreviewed legacy layout.
  The migration has not been exercised on a speaker; watchdog timing and cold boot remain open.
  Extraction of the SHA-256-pinned Capsule-14 44.90 OTA confirmed the pre-overlay boot list and
  vendor script order. This is host and image evidence, not a new cold-boot or watchdog test.
- The same stock image yielded the optional assistant ring tables. All 100 mapped `listening.json`
  frames have a channel at or above 254 before brightness scaling. Host render tests cover
  channel mapping, phase and fallback; they do not establish gamma or emitted light.
- On an RK3308 Mini stock unit, read-only ADB recovery verified all 97 LED
  JSON files against device SHA-256 hashes. The five assistant files differ
  byte-for-byte from Capsule-14 44.90. The Mini listening intro has 33 timed
  frames; its steady table has 51 zero-duration frames whose lit span grows
  with index. The framework's one-shot intro and level indexing are inferred
  from those assets, not a trace of the vendor player. Focused host race tests
  cover Mini frame order, intro-to-palette transition, phase preservation,
  invalid-asset fallback and Fat compatibility. Physical timing, brightness
  and optical parity remain unverified.
- Focused host race tests cover false-detection context and mute/enable generation, explicit
  save and replay refusal, per-model retraining input, and activation-scoped speaker commands.
  OpenCapsula has host regressions for ordered alarm snapshots, reconnect and same-origin alarm
  media, temporary output ownership, and opt-in announcement reply correlation and revocation.
  The native application dependency check excludes a separate HTTP, TLS or gRPC stack.
  A live local OpenCapsule server, revision `a17b2e757`, accepted a probe's
  authenticated v1 hello and issued `display_show` with `text: "1234"` after a
  synthesized voice request. This proves model tool selection and server
  forwarding, not a physical display write. The probe reported its lack of a
  physical display; the model then said it had none. Client and exact-run bus
  tests passed on the host, as did the native SDK's routed-run encoding tests.
- Recent Rockchip logs showed the circle hold threshold being reached without a manual
  activation. The daemon's input manager had no activation handler. After reconnecting it,
  simulator integration tests with `-race` passed: a circle hold with hands-free detection
  off opened the selected assistant's microphone and rendered the listening ring before
  release. Hold-to-talk release, short-tap suppression, and dismissal tests also passed.
  The fixed daemon has not been deployed to the speaker.
- The native SDK's transport, HTTP, remote gRPC, stream, UDP, listener, mDNS and primitive paths
  are covered on the host, including TLS verification against an embedded test CA and loopback
  sockets. Device DNS, trust-store contents and LAN reachability are unverified.
- AirPlay 2 host coverage includes protocol and crypto vectors, bit-exact ALAC, RTP decryption,
  session lifecycle, AAC-LC through FFmpeg and an independent pyatv loopback flow. No real sender
  or device was used; see [apps/airplay/README.md](../apps/airplay/README.md).
- Focused AirPlay tests passed with FFmpeg enabled: `/info`, authenticated
  realtime 48 kHz/24-bit ALAC negotiation, encrypted RTP decode and requested
  sink rate. The app still delivers 16-bit PCM; real sender selection and
  acoustic quality on Fat Capsula remain unverified.
- Focused daemon race tests exercise the untrimmed microphone feedback cue at
  the simulator mixer's digital output and the exclusive capture cue's drain.
  This is not a loudness comparison with physical TTS playback.
  `make app APP=soundboard LIBC=gnu` produced a single arm64 release package
  in `build/gnu/release/apps/`.
- MCP host coverage exercises the real HTTPS endpoint, scopes, protocol errors, staged uploads and
  session teardown. See [MCP.md](MCP.md#proof-level-and-limits).
- Both Amlogic platforms have profile, capability, frame-encoding and panel-probe coverage plus a
  Linux arm64 cross-compile. No Amlogic unit was probed; the stock clock-panel vendor ioctl is
  unrecovered and reported `UNVERIFIED`. See
  [HARDWARE.md](HARDWARE.md#amlogic-a113x-stock-buildroot-and-alpine-linux).
- Physical writer pacing (host, simulator backend, `-race`): a scripted sequence on a manual
  clock writes the same backend frames as the previous per-tick writer (explicit blanks with no
  selection and after release, static frames once, brightness changes, effect samples equal to
  the effect at its elapsed time); effect phase is unchanged across 16.6 ms, 33 ms and 1 s step
  gaps; the real loop takes no step for 300 ms of static output, writes a content, settings
  brightness or release change within 250 ms, samples an animation at about 30 steps/s, retries a
  failed write without another event, and keeps the liveness gauge fresh at a quarter of a 400 ms
  stall window with and without a presentation. Timed stock tables report their exact frame
  boundaries. Wakeup rates on a device and physical frame timing under load are not measured.
- `WatchRouting` (host, `-race`) follows router change notifications instead of a 4 Hz poll: it
  sends the current state, each change within 100 ms, nothing while nothing changes (including a
  recompute of another resource), and converges on the latest revision after a blocked send.
- The Fat channel ring (host, fake sysfs tree, `-race`) keeps its 36 descriptors open, writes
  only channels whose value changed with `pwrite` at offset 0, leaves a value changed behind its
  back until its 1 s resync rewrites every channel, and after an injected write error, `Close` or
  a removed channel rewrites every channel (reopening the failed descriptor). Visibility is still
  reported for the whole frame. The vendor kernel's handling of repeated `pwrite` on these
  attributes and the resulting syscall rate are not observed on a unit.
- App provenance: host tests cover the default (verifier-less) build reporting declared evidence
  as `PROVENANCE_UNVERIFIED` with the executable digest, the `-tags provenance` build verifying a
  genuine public-good Sigstore fixture and rejecting a wrong identity or digest, and the daemon
  discarding (and repeating) a verification that overlapped a package swap. No `PROVENANCE=1`
  daemon has run on a unit, and no shipped boot script passes `-trusted-root`.
- The compressed embedded Web UI bundle is host-verified against the previous `http.FileServer`
  handler for every bundle file and SPA route, with and without gzip acceptance, HEAD and an
  identity range (status, `Content-Type`, `Cache-Control`, `Location`, decoded bytes). A browser
  against a unit running this build has not been checked.
- Argon2id memory return: `TestDeriveKeyReturnsWorkingMemory` measures Go-mapped heap after one
  32 MiB derivation on the host — about 30-32 MiB above the pre-KDF baseline without the reclaim
  (even after a GC), 0 MiB with it — and `TestReclaimCoalesces` bounds reclaims to one running
  plus one queued pass. Device RSS after a login has not been measured on a unit.

## Environmental limits and unavailable paths

- **Namespaces and seccomp.** The stock kernel offers mount namespaces only. Sandboxing is a
  read-only mount namespace plus a distinct UID; native apps are trusted code.
- **Mini raw touch coordinates.** The Mini has no coordinate panel: `coordinates_available=false`
  and `full_raw_available=false`. Full-panel key delivery remains available. Fat has a coordinate
  panel; see the Fat Capsula operator testing below.
- **Amlogic bring-up.** Both Amlogic A113X platforms are implemented, but nothing on that board was
  probed. The stock clock panel's vendor ABI is unrecovered, so it is reported `UNVERIFIED`; no
  parity with the RK3308 is claimed.
- **Vendor system-service control.** `SystemService.ControlUnit` returns `UNIMPLEMENTED`.
- **Field-certified wakewords.** Every installed word is trained from its own recordings and runs
  on the processed tap; no speaker-independent keyword head ships, and each threshold is unverified
  for a new room.
- **Wi-Fi RF and provisioning.** Physical association, stock AP-mode scanning, DHCP/DNS/firewall
  behavior and captive-portal detection are unproven; the target firmware has no `hostapd`/`iw`.
- **A2DP listening parity.** The native endpoint registered and created a transport, but no
  sustained listening test with the conformant four-octet SBC SEP has completed, and no real AVRCP
  session has been recorded.
- **Photometry and acoustics.** No photometer or calibrated acoustic measurement exists.
- **Unpairing a user's source.** The path is exercised on the simulator and rejects supervised
  callers; a paired user source was deliberately not removed.
- **Resources.** 239,840 kB RAM with no swap and a 78.5 MiB `/data` partition bound daemon heap,
  logs and training; `/data` cannot hold two 40 MiB daemons, which is why a deployment keeps only
  one transient replacement.
- **Host test environment.** Host daemon integration tests need a matching host native runtime and
  metadata (`build/lib` or `CAPSULAD_NATIVE_LIB_DIR`); a target-platform library is not a usable
  host test runtime. Root Go tests do not cover nested modules. A failure that reproduces on
  pristine HEAD is environmental or pre-existing: record that comparison instead of treating it as
  a regression.

## Open gates

Each gate needs evidence beyond a host-only pass; a simulator or unit-test result never closes a
device, acoustic or optical gate.

1. **Optical output and brightness.** Measure emitted light and gamma for the ring and segment
   display, including the 5 % auto-brightness floor, and compare the standby baseline with the
   vendor firmware.
2. **Panel resolver on the unit.** With physical presses, confirm a bare volume tap steps exactly
   once with no added latency; the centre gate both held and released-then-edge; the
   opposite→centre→direction chain after its leading edge has acted; the ≤ 400 ms full-panel
   crossing resolving once with its completing edge suppressed and leading step reverted; a slow
   opposite pair staying two steps; a lone end-stop key staying a step; the 700 ms hold summon;
   full-capture-only circles; and that an unfinished sequence produces no further effect. Windows
   must follow the kernel timestamp even when the read loop is delayed. The centre→edge form is
   device-confirmed; the rest is not.
3. **Watchdog behavior on the unit.** `kill -STOP` the daemon and confirm the board resets about
   19–21 s later with `dw_wdt: keepalive missed, machine will reset`; with a throwaway build that
   wedges the output loop, confirm the health gate causes a reset after `no core progress for 10s`;
   confirm `S99capsulad.sh stop` keeps the board up inside the 5 min feeder window and `start`
   reclaims the timer without `EBUSY`; and confirm `disable` returns `/dev/watchdog` to the vendor
   chain. Record the driver-reported timeout and re-check the profile's `nowayout` facts while
   there.
4. **Power cycle and boot fallback.** Exercise a cold power cycle with the canonical service and
   dispatcher, `disable`/`enable`, vendor handback, overlay-wipe recovery, an official core update,
   and the per-application boot preference. Decide the boundary for vendor helpers that keep running
   (`okcall`, `stereoctl`, `telemetryd`, `snapclient`).
5. **Bluetooth A2DP and AVRCP.** Confirm the conformant four-octet SBC SEP is accepted; listen to
   the native path under real jitter; verify the first incoming connection after BlueZ autopowers
   the adapter and whether a peer that abandoned A2DP recovers on the same link after the one
   profile request; confirm PA-module removal timing around an active source; and record real
   AVRCP PDUs (`btmon`) for play/pause, `SetAbsoluteVolume` and next/previous. Confirm the
   connection cue once on the unit at an audible level. Pause a playing source from the Web UI,
   resume it from the source, and confirm the resumed transport is acquired (the daemon logs the
   suspended transport being released and the new stream starting), playback continues past the
   source's suspend timeout, the Web UI card returns, and no transport is released twice.
6. **mDNS on the device.** Save a label, confirm `.local` resolution, restart Avahi through the
   device init system and confirm re-adoption; verify a real write-time collision keeps the prior
   name with a visible error, an invalid label is rejected, and a Settings GET plus restart produces
   zero `SetHostName` calls.
7. **Acoustic assistant and wakeword behavior.** Evaluate the endpointer and each wakeword against
   real room noise, loud music and quiet speech over long durations; measure the multi-word
   ensemble (one frontend plus N heads at the 80 ms hop), the ~two-second all-word warm-up, and
   each word's acceptance at its own threshold. No window-accuracy or short-run result is a daily
   false-alarm rate.
8. **MicroPython on the unit.** Run a MicroPython package and observe its actual audio, display and
   network behavior after `APP_READY`; readiness alone is not enough.
9. **Wi-Fi and the setup AP.** Exercise a real association, the setup AP, DHCP/portal detection,
   AP teardown and a failed join; verify stock AP-mode scanning or prove its absence.
10. **Networking on the device.** From inside the app sandbox, dial a public host by name and
    verify the trust store, dial with a private CA, observe name-mismatch and missing-CA failures,
    confirm the sandbox resolver, allocate a LAN-reachable TCP/UDP listener (including the 5353 and
    Web UI port refusals and the 16-listener cap), and publish/browse an mDNS instance visible to a
    second LAN browser.
11. **Amlogic A113X bring-up.** Run `-platform amlogic-stock` and `-platform amlogic-alpine` on a
    unit; record the ring channel count and one rendered frame, which clock panel is fitted
    (IS31FL3236A or AW21036) and which panel interface exists, the real sink/source and mixer
    names, capture latency, the stock ambient-brightness response, whether `/dev/watchdog` can be
    disarmed, and whether the stock init list starts an overlay-only hook.
12. **Acoustic loudness and cost.** Listen at 5 / 10 / 30 / 60 / 100 % master, including cues,
    assistant replies and overlapping apps, and confirm the per-app ceiling audibly; measure the
    aarch64 cost of the per-app scratch pass and limiter on the RK3308.
13. **PulseAudio sink pin and per-stream volume.** On the unit, confirm `SetMasterVolume` pins the
    `master` sink at 100 % and reads every channel back to unity, and inspect `pactl list
    sink-inputs` for the framework stream. The pin covers the sink only; a non-unity per-stream
    sink-input volume is a separate stage that the pin neither sets nor reads back, so record
    whether stream-restore or another writer rescales framework output.
14. **One complete spoken assistant turn on the device.** Settle recognition of captured speech,
    the codec of the returned `play_url` body, playback, latency, an unprovisioned `xtoken_id`
    attach, and outbound TLS from inside the mount namespace.
15. **Radio and Home Assistant on the device.** Play a station on the unit (TLS/DNS inside the
    mount namespace, decoded PCM reaching the mixer, display states under real keys); point the
    Home Assistant bridge at a real MQTT broker and observe discovery, state republish, last-will
    availability and `release_hardware`.
16. **Packaging edge cases.** Install while the daemon is stopped and restart into the package; test
    a socket that fails for a reason other than absence; perform a real 65 MiB browser upload and a
    slow-link upload; and run `-single-app` on a dedicated deployment to confirm exactly one run
    reaches `APP_READY`, another app's launch is refused, Stop keeps the selected-provider restart
    rule, and the Web UI still serves.
17. **Web UI identity and Bluetooth rename on the device.** Open settings for a stopped app and the
    running clock, stop/launch the ring, and confirm no `denied cross-application access` and no
    reconnect loop; change the advertised name, confirm `Adapter1.Alias` and the phone-visible
    name, restart BlueZ and confirm persistence, then confirm the setup AP SSID derivation.
18. **Protocol freeze.** Do not freeze protocol schemas until the generated Go/Rust bindings and
    the script-host parity tests pass, including routed streaming and cancellation.
19. **Import the speaker CA on real clients.** On Firefox, iOS/iPadOS and Android, import the
    downloaded `capsulad-ca.crt` as a trust anchor and confirm the browser warning disappears and
    the Web UI opens without an exception. The certificate is now issued with CA basic constraints;
    existing certificates gain this only through `cert renew` or a fresh `auth init`.
20. **Complete a terminal-installer run on a unit.** Exercise the TUI end to end on a fresh data
    directory (ADB detection, backup, credentials before launch, Wi-Fi, first-party apps, Marusia
    migration/token, jingle choice) and the ADB identity-mismatch abort path. The host suites and a
    read-only detect/backup run pass; no full install through the TUI is recorded.
21. **Run-bound app calls and the OpenCapsula bridge on the unit.** With two packaged apps,
    discover an interface, call it through `apps_call` with the reported `run_id`, then replace or
    restart the target and confirm the old run is refused with `FAILED_PRECONDITION` and the
    replacement receives nothing. Confirm a streaming, undeclared or descriptor-less method is
    refused, and that the framework bridge still cannot reach install, settings, pairing or other
    administrator methods. Host regressions cover the bus binding and bridge decisions; no
    device inter-app call is recorded.
22. **Settings write-behind on flash.** On the unit, hold a volume key through a full sweep and
    count `settings.json` replacements (e.g. `inotifywait -m` on the data directory, or the file's
    inode/mtime sampled at 10 Hz): expect about one per second plus a final one, the file's
    `master_volume` equal to the last level, and no output-loop or watchdog-beat stall while it
    writes. Time one synchronous commit (file + directory fsync) on UBIFS/ext4, then `restart`
    through the boot service right after a ramp and confirm the level survived.
23. **Paused Now Playing card with a real phone.** On the unit with an iPhone (and one Android
    phone): play → Pause on the Web UI card → the card stays, shows the track as paused with Play
    and a frozen position, and the phone shows paused; Play on the card → the phone resumes, the
    daemon logs the new transport being acquired, and the card turns to playing within a second
    or two (no fallback toast). Pause on the phone itself → the card turns paused; resume on the
    phone → playing. Disconnect the phone while paused → the card reads "Nothing is playing".
    Connect a phone that is already paused (not playing since it connected) → no card. With two
    phones connected, pause one and play the other → the card follows the playing one. Record
    `busctl introspect org.bluez <player path>` while paused to confirm the phone keeps its
    `MediaPlayer1` with `Status=paused` and its `Track`; a phone that drops the player on pause
    shows no paused row, which is the documented limit.

## Fat Capsula (jailbroken stock, host-verified; hardware gates open)

A separate RK3308 `evb-dmic-pdm-v13` target runs on jailbroken stock firmware only.
All Fat Capsula hardware testing recorded here was performed by the device operator
on a real Capsule-14 running jailbroken stock firmware. Host tests and firmware analysis
are separate evidence. The operator reports testing the touch panel, gestures and centre
radius; LED ring channels and physical layout; the physical microphone mute switch,
microphone input and speaker output; and the installer over both USB ADB and network ADB.
This does not certify other revisions or cover every gesture, audio route, installer
recovery path, or subsequent build.

Operator observations establish EV_SW bit 4 = 0 muted and 1 unmuted; a clockwise
twelve-pixel G/R/B ring (`led1`–`led36`, pixel 0 at `led10`–`led12`); a separate G/R/B
indicator (`led37`–`led39`); and normalized touch `x = rawY`, `y = 1 - rawX`.
The mappings are assumed for hardware-matched Capsule-15, not device-verified there.
The framework fails closed on unknown switch state and keeps software mute independent.
There is no built-in Clock on Fat and no known software-controlled microphone GPIO gate.
No published release is claimed.

**Stock microphone mute (Capsule-14, digital capture).** The operator streamed mono S16LE
at 16 kHz from the stock PulseAudio `speex` source with `parec` and measured sample peaks.
The source delivered nonzero samples with the switch unmuted and all-zero samples with
the switch muted. `pactl` reported `Mute: no` → `Mute: yes` at unchanged 100% volume.
The six-channel `mics` source stayed unmuted at 100% but delivered zeros in both positions,
so it cannot establish whether the switch also cuts the microphones electrically. This
verifies mute on the normal stock capture path, not an electrical cutoff or capsulad capture.

The Fat mute contract specifies steady red logical pixels 4–7, immediate
transitions, and distinct framework playback cues on effective mute edges.
Host regression coverage exercises submitted simulator ring frames and switch
state reconciliation; it is not optical or acoustic evidence. On an authorized
device, check all four positions and both sounds while toggling the physical
switch and software preference, including overlapping mutes, startup and
restoration of the selected ring baseline.

Hardware Test's Fat partial-mode press feedback tracks held physical contacts
using opt-in `WatchInput.observe_contacts` ID-only snapshots; default input
subscribers are unchanged. A stationary two-finger raw chord switches to
partial gesture logging after both lifts, restart restores raw mode, and press
feedback releases to black. Partial circles remain framework volume controls.
Host checks do not establish physical touch behavior or emitted light.

**Stock volume ring host evidence.** The public Capsule-14 44.90 OTA and extracted
`voice-agent` binary are identified by hashes in
[fat-capsula-lights.md](hardware/fat-capsula-lights.md#volume-animation-recovered-from-public-stock-firmware-static-analysis).
On macOS, the following focused race-enabled command uses the extracted stock
`volume.json` and `volume_mute.json` supplied locally (they are not bundled):

```sh
CAPSULAD_STOCK_LED_DIR=/tmp/capsula14-stock CGO_ENABLED=1 \
  go test -race -ldflags='-linkmode=external' ./internal/daemon \
  -run 'TestStockVolume|TestVolumeOSDSupersededTimerKeepsOverlay|TestStartup' -count=1
```

The real-asset test checks that 1% selects day frame 3, placing leading
entry 0 at logical pixel 0 (`00/46/3c`) and leaving pixel 9 dark. It samples
the advancing fill across the ring, checks 50% frame 179 at pixel 0
(`57/cb/00`), and checks the mute frame at 415 ms at pixel 0 (`00/54/48`).
Synthetic tests identify every asset entry and destination, including the
omitted wrap companion, and cover frame lifetime, repeated-step continuity and deadline extension, capture
expiry and cleanup. An operator reported the previous mapping lit channels 1–3
at low volume instead of the 12:30 pixel; the corrected mapping has not been
checked optically. These checks exercise the host renderer and routing, not an
optical output measurement. Asset availability, the 16.6 ms output cadence
under device load, output brightness, physical direction, interaction with
other captures, day/night selection and continuous
adjustment parity still need device verification. The framework's retargeting
and fade are approximations, not proven copies of stock timing.

RK3308 Mini stock volume uses its own 101-frame, 12-color day table rather
than Fat's 360-frame table. The recovered 51-frame mute table matches Fat's
file and entry 12 duplicates entry 0 in every frame; the framework drops
the duplicate. Mini's render and timing choices are based on assets and
host behavior, not a trace of its stock player. The framework-generated
green/empty fallback remains available.
Focused host race tests passed with the recovered Mini and Fat tables.
Mini coverage includes selected backend frames, independent ring and
segment expiry, microphone admission and restoration of the ring baseline.
Earlier focused host regressions
`TestMiniVolumeRingAndSegmentLifecycle`,
`TestMiniVolumePreservesMicrophoneRingCapture`,
`TestMiniVolumeYieldsDuringBaselineMicrophoneAdmission`, and
`TestMiniVolumeBackendFrames` cover capture generations, captured and baseline
listening indications, admission, segment feedback, zero, cancellation, ring
backend frames and release. Router priority tests
cover foreground and background acquisition in both orders and restoration.
On macOS, `CGO_ENABLED=1 go test -race -ldflags='-linkmode=external' ./internal/routing ./internal/daemon -run 'TestBackgroundRing|TestMiniVolume|TestStockVolume|TestVolumeOSD' -count=1`
passed. These are host checks, not evidence of physical brightness, orientation
or timing on Rockchip or Amlogic Mini. No device access was performed.

On a deployed Fat unit, use Hardware Test to observe each logical ring pixel
in red, green and blue, then check the white touch-direction markers and
all-white centre response. The visual run also performs an audio check; it
requires an unmuted public state and terminates if mute or an unavailable state
is detected. Stop that run, set `capsulad-cli settings app
org.capsulad.hardwaretest mute_observe=true`, then start the app to observe switch
state logs and the normal indicator without ring, touch or audio captures. Stop
it and set `mute_observe=false` before restarting the visual test; the setting is
read once at startup. Polling is not atomic.
These use normal app and daemon interfaces, not raw channel or switch probing.
The visual and mute checks require an operator; host tests are not a substitute.

Detailed evidence and remaining limits:

- Platform evidence: [fat-capsula-platform.md](hardware/fat-capsula-platform.md)
- Input evidence: [fat-capsula-input.md](hardware/fat-capsula-input.md)
- LED/display evidence: [fat-capsula-lights.md](hardware/fat-capsula-lights.md)
- Hardware index: [HARDWARE.md](HARDWARE.md#fat-capsula-jailbroken-stock-host-verified-hardware-gates-open)
