# OpenCapsula

[OpenCapsula](https://github.com/yawaflua/OpenCapsule) is a first-party
`voice_assistant` client for an OpenCapsule server. A framework activation opens
the ring, captures the request with an energy endpointer and streams 16 kHz mono
PCM to the server's `/v1/stream` websocket. The reply plays through the framework
playback endpoint; the server can also ask the speaker to read the volume, control
a Bluetooth source or end the conversation.

The app is supervised like any other package. It is not a system app and does
not replace the daemon or its bundled providers.

**Release prerequisite:** Rebuild and install both the capsulad core and its
matching native SDK runtime before offering app version 0.2.0. The core must
provide the `system.ring.assistant.*` presentation presets,
`AssistantService.ControlSpeaker`, quiet captures, and default-assistant
microphone admission. The native runtime must carry the matching quiet-capture
and default-assistant audio capture descriptors. The app does not substitute
older ring presets or fall back to unguarded microphone capture.

## Operator setup

1. Install the matching core and native runtime above, then install and select
   the package as the speaker's voice assistant:
   ```sh
   capsulad-cli app install org.capsulad.opencapsula-0.2.0.tar.gz
   capsulad-cli app start org.capsulad.opencapsula
   ```
   The Web UI's application page and the assistant selection use the same
   `voice_assistant` role.
2. Open the OpenCapsule server's panel and copy the device stream URL and the
   device token. The default server URL assumes the server runs on the speaker
   host at port 8080; a typical LAN deployment is
   `ws://192.168.1.10:8080/v1/stream`. Use `wss://` when the server terminates
   TLS with a certificate the speaker's system trust store accepts.
3. Set **OpenCapsule server URL** and **Device token** in the app settings. Both
   are validated on the next settings snapshot; an invalid URL or a field of the
   wrong JSON type is rejected and the last good value stays in effect. A new URL
   or token is used by the next connection, not by a connection already up.
4. Optionally set language, location, and IANA time zone, and choose whether to
   enable local follow-up questions and earcons. Separately opt in to spoken
   replies to server announcements if desired. Leave **Device ID** empty to use
   the framework's stable device ID.

The package has no assets and no writable data directory. The token is stored by
the framework as a masked setting and is delivered in clear only to this app; it
is sent in the websocket and same-origin media request `Authorization: Bearer`
headers. Both requests use the URL and token snapshot taken for that connection.

## What a turn does

- Any framework activation (`wakeword`, touch or API) begins a conversation.
- The ring presentation is opened before capture, because the framework requires
  a visible indication before it delivers microphone audio. Framework-generated
  listening follows input level; an available Fat stock listening animation
  replaces that level feedback. Thinking is a blue chase, speaking is green and
  level-reactive, errors are red and a lost link is amber.
- The microphone is opened with an explicit 16 kHz mono `PCM_S16LE` preference.
  The app validates the started format and refuses a capture that is not 16 kHz
  mono PCM16, because that is what the server protocol accepts.
- An energy VAD keeps 300 ms of pre-roll. Speech onset sends `turn_start`, then
  the pre-roll, then live PCM. For wakeword and summon turns, sustained silence
  or server `listen_end` sends `turn_end`. For a hold-to-talk touch, the matched
  release ends input instead; a pause does not. No speech on the initial turn
  shows the error indication; a quiet follow-up simply returns to idle.
  A safety limit bounds long holds.
- Reply audio is played at the `ready` output format, which must be LINEAR16 mono
  at 16 kHz or 24 kHz. The writer paces chunks at real time and drains the
  framework playback tail after `turn_complete` before a follow-up.
- With follow-up enabled, the app listens for another question within
  `follow_up_timeout_ms` without another wake word. No speech, a failed turn, a
  `conversation.end` command or follow-up disabled returns everything to idle.
- A new activation while thinking or speaking aborts playback, sends
  `turn_cancel`, and starts a new conversation.
- The `dismiss` action aborts listening and playback and releases the microphone,
  ring and conversation.
- Server-originated remote turns and announcements are playback-only by default.
  Opt in with `announcement_replies`, independently of `follow_up`. Only the
  selected voice assistant may open a bounded microphone window after an
  announcement requesting a reply has played and a fresh indication is shown.
  The daemon enforces the default-assistant role, visible indication, audible
  cue and mute gates; losing the role or turning off consent cancels listening.
  Only speech after onset goes to the configured server; there is no pre-roll.
  Consent to answer does not grant the server device command authority for that turn.
  The answer's `turn_start` carries `reply_to`; a declined answer sends a
  correlated cancellation. Duplicate or overlapping remote turns close the
  link for reconnect because untagged PCM cannot safely be attributed.

## Announced capabilities

Only the actions below can appear in the device hello. Ring and display
actions are advertised only when the framework reports the corresponding
usable resource at connection time.

| Action | Behavior |
|---|---|
| `volume.get` | Reads the framework master volume as `level` 0..100; zero is output-muted. |
| `volume.set`, `volume.adjust`, `volume.mute` | Use the active authorized conversation's `AssistantService.ControlSpeaker` operation. Mute restores the prior nonzero level on unmute. |
| `media.status` | Reports the session's OpenCapsule stream, a playing or paused standard media provider, or the Bluetooth AVRCP source. |
| `media.control` | Controls the active OpenCapsule stream (`play`, `pause`, `toggle`, `stop`), or a standard provider or Bluetooth source (`play`, `pause`, `toggle`, `next`, `previous`). |
| `media.play_url`, `media.play_search` | Ask the configured server's `/v1/media` endpoint to resolve a URL or search query and stream 48 kHz mono PCM through framework playback. |
| `light.night` | Turns a temporary warm ring light on or removes it. Off leaves unrelated ring scenes alone. |
| `ring.set`, `ring.reset` | Queue or cancel a temporary scene. Brightness scales the scene's local colors, not device gain. Fixed assistant presets do not accept brightness adjustments. |
| `display.show`, `display.reset` | Queue text, clock, blank or an awake/sleepy preset, or release to the configured baseline (`face` or reset). Clock needs the standard clock provider; manual display brightness is not supported. |
| `sensors.get` | Reports available output and ambient sensor support, calibrated lux when available, effective mic mute, turn state and pending/visible app overrides. Does not read touch history or infer sleep. |
| `conversation.end` | Lets the current reply finish, then goes idle instead of following up. |

Speaker volume changes are scoped by the framework to a live authorized assistant
conversation. Bluetooth pairing, connect, disconnect and device listing are not
announced; they remain administrator operations.

Surface requests expire after 10 minutes by default (12 hours maximum).
They are queued until the conversation finishes; replies report `pending`,
not a guarantee of visible output. The framework must support quiet captures:
ordinary captures take priority and microphone admission suppresses quiet ring
output. An initially unselected capture has up to two seconds to become
selected. A preempted override ends rather than reclaiming the resource. Reset,
idle dismissal, expiry and disconnect restore normal routing without changing
the user's durable ring or display preferences.

Every announced command is answered with `command_result` on a bounded
goroutine, so a slow Bluetooth or settings call never stalls the turn or the
websocket reader.

## Connection behavior

The app dials through `capsulad.OpenTCP` (verified TLS for `wss`, system roots)
and the shared `capsulad/sdk/websocket` client. The production binary does not
import `net/http`, `crypto/tls` or a gRPC stack. A failed attempt backs off from
1 s to 30 s; a successful `ready` resets the delay. A framework activation wakes
a backoff sleep once, but an immediately failing dial still backs off before the
next attempt, so a broken server cannot busy-loop the speaker. A websocket ping
every 20 s with a 10 s pong deadline drops a half-open link.

## Server alarms and timers

- The v1 `alarms` push replaces the complete upcoming schedule, including with
  an empty list. The app schedules by relative milliseconds and stable alarm
  ID, with at most 256 occurrences per snapshot and a 30-day lookahead. An
  invalid snapshot is ignored as a unit. Occurrences at least two minutes
  late or repeated within two minutes of the last firing for that ID are skipped.
  The recent-ID history holds 1024 IDs; new IDs are skipped if it is full.
- Alarms work through websocket reconnects and outages for the lifetime of the
  app run. One alarm rings at a time, oldest due first. A push changes upcoming
  alarms, not the one already ringing. Ringing interrupts the current assistant
  turn and ends on the normal dismiss gesture or action, after ten minutes, or
  when the app stops. Dismissal does not start a new turn.
- The app uses an amber ring and plays audio through normal framework
  presentation and playback, including on Fat. It neither edits the local Clock
  schedule nor dismisses Clock alerts. Releasing the alarm restores the
  framework-selected baseline. The app does not pause other media providers.
  A foreground presentation may hide the alarm's quiet ring lease without
  silencing its audio.
- A music query is searched on the emitting server's same-origin `/v1/media`
  endpoint only while a matching device link and settings are current. If
  music is absent, unavailable after a five-second startup window, fails,
  ends, or loses its matching link or settings, the app plays the offline chime. Positive
  `volume` caps the alarm's PCM gain without changing master volume or
  overriding output mute. Microphone mute is independent: ringing opens no
  microphone.

## Known limits

- The OpenCapsule server must speak protocol version 1 on the configured path.
  Remote turns, announcements and pushed alarms are advertised. Plugins, server
  wake word and the `wake_stream` extension are not implemented or advertised.
- Reply audio must be LINEAR16 mono at 16 kHz or 24 kHz. Other `ready` output
  formats are rejected with a clear log line and the link reconnects with
  backoff. The app does not resample.
- The microphone must deliver 16 kHz mono PCM16. A backend that reports another
  format ends the turn instead of sending a stream the server would misread.
- If the guarded default-assistant microphone cannot open, the app declines
  the announcement answer rather than reopening an ordinary microphone.
  Bluetooth pairing and discoverability remain administrator-controlled.
- URL and search playback depend on the server's media endpoint and decoder;
  redirects are rejected and media is stopped when the device link disconnects.
  Next and previous are unavailable for the session's server media stream.

## Upstream parity inventory

Compared with upstream [a17b2e7575deff1a7bec812d40792ede8fe6517a](https://github.com/yawaflua/OpenCapsule/tree/a17b2e7575deff1a7bec812d40792ede8fe6517a),
especially its [`internal/models/message.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/models/message.go),
[`internal/models/command.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/models/command.go)
and [`internal/agent/session.go`](https://github.com/yawaflua/OpenCapsule/blob/a17b2e7575deff1a7bec812d40792ede8fe6517a/internal/agent/session.go):

| Upstream speaker feature | Capsulad status |
|---|---|
| Device hello, ready, PCM turns, transcripts, command results, cancellation, server VAD, follow-up | Implemented; transcript content is not logged. |
| Volume read/set/adjust/mute | Public conversation-scoped framework control. |
| Media status and transport | Same-origin server URL/search streaming and transport; standard app media contract and Bluetooth fallback. Available operations depend on the selected source. |
| Bluetooth pair/connect/disconnect/list | Administrator-owned pairing and peer controls; no remote peer administration by this app. |
| Remote turn and announcement | Playback by default; `announce.listen` and correlated `reply_to` supported only with explicit opt-in, provider selection and the framework mic gates. Duplicate or overlapping turns cause reconnect. |
| Pushed alarms | App-lifetime relative scheduling, same-origin alarm music and offline chimes; independent of native Clock alarms. See [Server alarms and timers](#server-alarms-and-timers). |
| Server wake stream and buffered idle audio | Not advertised: framework wakeword detection owns idle microphone access; this app opens capture only during a turn. |
| Ring, display, night light and sensors commands | Temporary run-owned outputs and public sensor observations; no device brightness writes, persistent night light, raw touch history, or inferred sleep state. |
| Local/catalog plugins and device self-update | Not executed: separately packaged supervised apps and administrator-managed deployment replace arbitrary downloaded plugins and self-overwriting binaries. |
| Host provisioning / root SSH | Administrator uses the framework installer and coordinated deploy CLI, not a command from the server. |

## Attribution

The wire protocol names and message shapes are compatible with
[OpenCapsule](https://github.com/yawaflua/OpenCapsule), licensed under the Apache
License 2.0. This app is an independent implementation; the reference was read
for protocol compatibility, and no source file was copied. See the repository's
`LICENSE` and the upstream `AUTHORS` file for the reference project's notices.
