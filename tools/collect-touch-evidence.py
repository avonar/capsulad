#!/usr/bin/env python3
"""Guide physical touch trials and collect shareable Capsulad evidence over ADB."""

import argparse
from bisect import bisect_right
from datetime import datetime, timezone
import ipaddress
import json
from pathlib import Path
import re
import shlex
import struct
import subprocess
import threading
import time
import zipfile


APP = "org.capsulad.hardwaretest"
PLATFORMS = {1: "rockchip-mini", 4: "fat-capsula"}
DURATION = 1800  # remote readers also expire if the host loses its connection
FORMAT = re.compile(r"^\s*(\S+)\s+(\S+)\s+(\S+)\s+(.*)$")
DURATION_PART = re.compile(r"(\d+(?:\.\d+)?)(ms|µs|ns|h|m|s)")
UNIT_MS = {"h": 3600000, "m": 60000, "s": 1000, "ms": 1, "µs": .001, "ns": .000001}
INPUT_LOG = re.compile(r"(?:panel (?:gesture |centre -> |full-panel |key )|key (?:center|primary|play_pause|volume_up|volume_down|mic_toggle) |(?:duplicate |framework )?talk |framework primary gesture )")
APP_LOG = re.compile(r"hardwaretest: (?:touch capture: |touch contact id=|key |gesture |gesture logging active |switching to gesture logging: |touch input |.* capture (?:ended|released)|stopping ring test)")
NAMED_SECRET = re.compile(r"(?i)\b(?:ssid|psk|password|passphrase|authorization|credentials?|(?:access[_ -]?|refresh[_ -]?)?token|secret|(?:hardware[_ -]?)?serial(?:[_ -]?number)?|(?:device|boot)[_ -]?id)\b\s*[:=]\s*.*")
NETWORK = re.compile(r"(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b|\b(?:\d{1,3}\.){3}\d{1,3}\b|(?<!\w)[0-9a-f:]{2,}(?:%[\w.-]+)?(?!\w)")
EVENT = struct.Struct("<qqHHi")  # native 64-bit little-endian Linux input_event
EXIT_MARKER = "__TOUCH_EVIDENCE_RC__"
PROBE = "printf 'CAPSULAD\\n\\r\\001'"
PROBE_BYTES = b"CAPSULAD\n\r\x01"
RAW_TTY = "stty raw -echo 2>/dev/null || exit 1; "


class EvidenceError(Exception):
    pass


class Finish(Exception):
    pass


def now_ms():
    return time.monotonic_ns() // 1_000_000


def redact(text, identifiers):
    for value in identifiers:
        if value:
            text = text.replace(value, "[redacted]")
    text = NAMED_SECRET.sub("[redacted field]", text)

    def network_value(match):
        value = match[0]
        if value.count(":") < 2 and "." not in value and "-" not in value:
            return value
        if re.fullmatch(r"(?:[a-fA-F0-9]{2}[:-]){5}[a-fA-F0-9]{2}", value):
            return "[redacted address]"
        try:
            ipaddress.ip_address(value)
        except ValueError:
            return value
        return "[redacted address]"

    return NETWORK.sub(network_value, text)


def parse_log(line):
    match = FORMAT.match(line.rstrip())
    if not match:
        return None
    stamp, level, source, message = match.groups()
    parts = DURATION_PART.findall(stamp)
    if not parts or "".join(number + unit for number, unit in parts) != stamp:
        return None
    ms = round(sum(float(number) * UNIT_MS[unit] for number, unit in parts))
    return ms, level, source, message


def relevant(source, message):
    return bool(
        (source == "input" and INPUT_LOG.match(message))
        or (source == "daemon" and message.startswith(("full-panel swipe reverted ", "physical microphone switch raw=")))
        or (source.endswith("/" + APP) and APP_LOG.match(message))
    )


class Device:
    def __init__(self, adb, serial, transport):
        self.serial = serial
        self.adb = [adb, "-t", transport] if transport else [adb, "-s", serial]
        self.cli_path = self.data_dir = None
        self.binary_mode = None

    def shell(self, command):
        return self.adb + ["shell", command]

    def binary_shell(self, command):
        if self.binary_mode is None:
            for mode in ("exec-out", "shell"):
                prefix = RAW_TTY if mode == "shell" else ""
                try:
                    out = subprocess.run(self.adb + [mode, prefix + PROBE],
                                         stdin=subprocess.DEVNULL, capture_output=True, timeout=5)
                except subprocess.TimeoutExpired:
                    continue
                if out.returncode == 0 and out.stdout == PROBE_BYTES:
                    self.binary_mode = mode
                    break
            else:
                raise EvidenceError("ADB could not provide a byte-exact stream; raw capture is unavailable.")
        prefix = RAW_TTY if self.binary_mode == "shell" else ""
        return self.adb + [self.binary_mode, prefix + "exec 2>/dev/null; " + command]

    def read(self, command):
        # Legacy stock adbd can return host success even if the remote shell failed.
        command += f"; rc=$?; printf '\\n{EXIT_MARKER}%d\\n' \"$rc\""
        try:
            out = subprocess.run(self.shell(command), stdin=subprocess.DEVNULL, capture_output=True, timeout=12)
        except subprocess.TimeoutExpired as exc:
            raise EvidenceError("An ADB command timed out.") from exc
        text = out.stdout.decode("utf-8", "replace").replace("\r\n", "\n").rstrip("\n")
        payload, _, code = text.rpartition("\n" + EXIT_MARKER)
        if out.returncode or code != "0":
            raise EvidenceError("An ADB/daemon command failed. Check that the speaker is still connected and capsulad is running.")
        return payload

    def command(self, *args):
        return shlex.join([self.cli_path, "-data-dir", self.data_dir, *args])

    def status(self):
        before = now_ms()
        try:
            obj = json.loads(self.read(self.command("-json", "status")))
            uptime = obj["status"].get("uptime_ms", 0)
            if not isinstance(uptime, int) or not obj["device"].get("boot_id"):
                raise ValueError
        except (ValueError, KeyError, TypeError, AttributeError) as exc:
            raise EvidenceError("capsulad status did not include a usable daemon clock and boot identity.") from exc
        return obj, (before, now_ms(), uptime)

    def discover(self):
        path = self.read("command -v capsulad-cli || true").strip()
        for directory in ("/data/capsulad", "/data/capsdemo"):
            local = directory + "/capsulad-cli"
            for cli in dict.fromkeys(p for p in (local, path) if p.startswith("/")):
                self.cli_path, self.data_dir = cli, directory
                try:
                    return self.status()[0]["device"].get("target_platform")
                except EvidenceError:
                    continue
        return None

    def raw_command(self, kind):
        # Do not assume event numbers or read unrelated endpoints (e.g. Fat's mic switch).
        wanted = "hy46xx_ts" if kind == "fat-capsula" else "gpio-keys"
        nodes = self.read(
            'for f in /sys/class/input/event*/device/name; do '
            '[ -r "$f" ] || continue; IFS= read -r n < "$f"; '
            'p=${f%/device/name}; printf "%s %s\\n" "${p##*/}" "$n"; done'
        )
        names = [name for row in nodes.splitlines() for name, _, label in [row.partition(" ")]
                 if label == wanted and re.fullmatch(r"event[0-9]+", name)]
        if len(names) != 1:
            raise EvidenceError("The touch event node could not be identified unambiguously.")
        # Probe cat's ELF header byte-for-byte; stock need not ship od or timeout.
        try:
            abi = subprocess.run(self.binary_shell('p=$(command -v cat) && dd if="$p" bs=6 count=1'),
                                 stdin=subprocess.DEVNULL, capture_output=True, timeout=5)
        except subprocess.TimeoutExpired as exc:
            raise EvidenceError("The raw reader ABI probe timed out.") from exc
        if abi.returncode or abi.stdout != b"\x7fELF\x02\x01":
            raise EvidenceError("Cannot verify a 64-bit little-endian cat using device dd.")
        node = "/dev/input/" + names[0]
        reader = (
            'exec 3< "$1" || exit 1; printf "READY\\n"; '
            'cat <&3 & reader=$!; '
            '(sleep "$2" & timer=$!; trap \'kill "$timer" 2>/dev/null; exit\' HUP INT TERM; '
            'wait "$timer" && kill "$reader" 2>/dev/null) & guard=$!; '
            'trap \'kill "$guard" "$reader" 2>/dev/null; wait "$guard" "$reader" 2>/dev/null\' EXIT; '
            'trap \'exit 1\' HUP INT TERM; wait "$reader"'
        )
        cmd = shlex.join(["sh", "-c", reader, "touch-reader", node, str(DURATION)])
        return cmd, {"node": names[0], "name": wanted, "abi": "linux-input-event-64-le"}


class Stream:
    """One bounded reader; a closed ADB process is not proof of an idle panel."""
    def __init__(self, argv, decode, limit):
        self.records = []
        self.records_lock = threading.Lock()
        self.ready = threading.Event()
        self.closed = threading.Event()
        self.limit_hit = False
        self.tail_bytes = 0
        self.returncode = None
        self.ended_early = False
        self.proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.thread = threading.Thread(target=self.read, args=(decode, limit), daemon=True)
        self.thread.start()

    def read(self, decode, limit):
        try:
            for record in decode(self.proc.stdout, self):
                with self.records_lock:
                    if len(self.records) == limit:
                        self.limit_hit = True
                        break
                    self.records.append(record)
        finally:
            self.closed.set()

    def discard_from(self, checkpoint):
        with self.records_lock:
            del self.records[checkpoint:]

    def checkpoint(self):
        with self.records_lock:
            return len(self.records)

    def close(self):
        self.returncode = self.proc.poll()
        self.ended_early = self.closed.is_set() or self.returncode is not None
        try:
            if self.returncode is None:
                self.proc.terminate()
            self.proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            self.proc.wait(timeout=2)
        self.thread.join(timeout=2)
        self.proc.stdout.close()


def daemon_records(pipe, stream, identifiers, minimum_ms):
    for line in pipe:
        entry = parse_log(line.decode("utf-8", "replace"))
        if entry is None:
            continue
        stream.ready.set()
        ms, level, source, message = entry
        if ms >= minimum_ms and relevant(source, message):
            yield {"daemon_ms": ms, "host_received_ms": now_ms(), "level": level,
                   "source": APP if source.endswith("/" + APP) else source,
                   "message": redact(message, identifiers)}


def raw_records(pipe, stream):
    if pipe.readline() != b"READY\n":
        return
    stream.ready.set()
    pending = b""
    while True:
        chunk = pipe.read1(8192)
        if not chunk:
            stream.tail_bytes = len(pending)
            return
        arrived = now_ms()
        pending += chunk
        n = len(pending) // EVENT.size * EVENT.size
        for seconds, usec, kind, code, value in EVENT.iter_unpack(memoryview(pending)[:n]):
            yield {"kernel_us": seconds * 1_000_000 + usec, "host_received_ms": arrived,
                   "type": kind, "code": code, "value": value}
        pending = pending[n:]


def card(prefix, actions, repeat=()):
    for index, (action, instruction) in enumerate(actions, 1):
        for rep in range(1, 3 if any(action.startswith(part) for part in repeat) else 2):
            yield f"{prefix}{index:02d}-{rep}", action, instruction


FAT = [
    ("centre", "Tap the centre once."),
    *[(f"rim-{side}", f"Tap near the {side} rim once.") for side in ("top", "right", "bottom", "left")],
    *[(f"swipe-{side}", f"Swipe {side} across the entire panel in one straight motion.") for side in ("right", "left", "up", "down")],
    ("hold", "Hold the centre for one second, then lift. Did listening start during the hold, after lifting, or not at all?"),
    ("double-tap", "Quickly tap the centre twice, about a fifth of a second apart."),
    ("circle-cw", "Draw one clockwise circle around the centre without lifting."),
    ("circle-ccw", "Draw one counter-clockwise circle around the centre without lifting."),
    ("arc", "Swipe left to right in a shallow arc. Note whether media or volume changed."),
    ("two-finger", "Tap with two fingertips at once, then lift both."),
]
MINI = [
    *[(f"tap-{key}", f"Tap {key} once.") for key in ("the unmarked centre", "volume +", "volume −", "the circle", "the microphone key")],
    *[(f"correction-{label}-{speed}", f"Tap volume {a}, then separately tap volume {b} {delay}. Lift between taps; do not slide. Note volume and track changes.")
      for label, a, b in (("up-down", "+", "−"), ("down-up", "−", "+"))
      for speed, delay in (("fast", "as quickly as you can"), ("medium", "about a third of a second later"), ("slow", "about half a second later"))],
    ("correction-three", "Tap volume +, volume −, volume + as three quick separate taps."),
    *[(f"centre-{label}-{speed}", f"Tap the unmarked centre, lift, then tap volume {sign} {delay}.")
      for label, sign in (("up", "+"), ("down", "−"))
      for speed, delay in (("fast", "immediately"), ("medium", "about a third of a second later"), ("slow", "about three quarters of a second later"))],
    *[(f"swipe-{axis}-{speed}", f"{speed.capitalize()} swipe {direction} across the whole panel without lifting.")
      for axis, direction in (("right", "from volume − to +"), ("left", "from volume + to −"),
                              ("up", "from circle through centre to microphone"), ("down", "from microphone through centre to circle"))
      for speed in ("fast", "slow")],
    ("hold-circle", "Hold the circle for one second, then lift. Did listening start during the hold, after lifting, or not at all?"),
    ("hold-centre", "Hold the centre for one second, then lift. Did listening start?"),
    ("double-circle", "Quickly tap the circle twice."),
    ("double-centre", "Quickly tap the centre twice."),
]


def prompt(message):
    try:
        return input(message).strip()
    except EOFError as exc:
        raise Finish from exc


def ready(message):
    if prompt(message + " [Enter to continue, q to finish] ").lower() == "q":
        raise Finish


def audio_state(status):
    audio = status.get("audio")
    if isinstance(audio, dict):  # encoding/json omits zero-valued protobuf fields
        return {"volume": audio.get("master_volume", 0), "muted": audio.get("microphone_muted", False)}
    return None


def public_status(status, identifiers):
    dev = status["device"]
    output = {key: redact(dev[key], identifiers) for key in
              ("model", "board_revision", "soc", "kernel", "firmware", "daemon_version") if isinstance(dev.get(key), str)}
    return {"device": output, "audio": audio_state(status)}


def audio_text(audio):
    if audio is None:
        return "volume and microphone state unknown"
    return f"volume {audio['volume']:.1%}, microphone {'muted' if audio['muted'] else 'live'}"


def stamp(anchor):
    before, after, uptime = anchor
    return {"host_before_ms": before, "host_after_ms": after, "daemon_uptime_ms": uptime}


def wait_for_log(stream, start, prefix):
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline and not stream.closed.is_set():
        if any(record["source"] == APP and record["message"].startswith(prefix) for record in stream.records[start:]):
            return True
        time.sleep(.1)
    return False


def run_cards(trials, mode, actions, streams, identifiers):
    for ident, action, instruction in actions:
        details = {"id": ident, "mode": mode, "action": action, "instruction": instruction}
        while True:
            checkpoints = [(stream, stream.checkpoint()) for stream in streams.values()]
            trial = {**details, "state": "interrupted", "host_begin_ms": now_ms(),
                     "open_sources": [name for name, stream in streams.items()
                                      if stream.ready.is_set() and not stream.closed.is_set()]}
            discard = False
            try:
                print(f"\nDo it now — {ident}: {instruction}")
                answer = prompt("What happened? [Enter: unknown]  [r] Retry  [s] Skip  [q] Finish: ")
                command = answer.lower()
                retry = command in ("r", "retry")
                discard = retry or command in ("s", "q")
                if retry or not discard:
                    time.sleep(1)  # let release-triggered decisions drain before closing this attempt
                if not discard:
                    trial["observation"] = redact(answer, identifiers) if answer else None
                    trial["state"] = "performed"
            finally:
                if discard:
                    for stream, checkpoint in checkpoints:
                        stream.discard_from(checkpoint)
                else:
                    trial["host_end_ms"] = now_ms()
                    trials.append(trial)
            if retry:
                print("Attempt discarded. Repeat the same action when it appears below.")
                continue
            if command == "q":
                raise Finish
            if command == "s":
                trials.append({**details, "state": "skipped"})
            break


def hardware_test(device, log, base, trials, streams, identifiers):
    status, _ = device.status()
    active = {1, 2, 3}
    if any(run.get("app_id") == APP and run.get("state") in active for run in status.get("runs") or []):
        return "skipped: Hardware Test was already running; not owned by collector"
    if not any(row.split()[:1] == [APP] for row in device.read(device.command("app", "list")).splitlines()):
        return "skipped: Hardware Test is not installed"
    current = audio_state(status)
    if base is None or base["muted"] or current is None or current["muted"]:
        return "skipped: Hardware Test requires an unmuted microphone"
    if log is None or not log.ready.is_set() or log.closed.is_set():
        return "skipped: Hardware Test capture mode could not be verified without the log stream"
    ready("Optional Fat app pass: Hardware Test will play a tone and use the mic for its test. No audio is saved by this collector.")
    index = len(log.records)
    try:
        plan = device.read(device.command("app", "start", APP))
    except (EvidenceError, KeyboardInterrupt):
        print("Hardware Test launch could not be verified. If it opened, close it on the speaker before continuing.")
        raise
    match = re.search(r"\brun=([\w.-]+)\s+invocation=\S+\s+spawned=true\b", plan)
    if not match:
        return "skipped: collector did not receive confirmation of a new Hardware Test run"
    run = match[1]
    result = "full_raw only"
    try:
        if not wait_for_log(log, index, "hardwaretest: touch capture: active (full-panel raw)"):
            return "Hardware Test did not confirm full-raw mode"
        raw_actions = FAT[:5] + [("arc", "Swipe left to right in a shallow arc.")]
        run_cards(trials, "hardware-test-full-raw", card("FR", raw_actions), streams, identifiers)
        index = len(log.records)
        ready("Next is the mode switch. After pressing Enter, tap with two fingertips together and lift them promptly.")
        if wait_for_log(log, index, "hardwaretest: gesture logging active (partial capture)"):
            selected = {"centre", "swipe-right", "swipe-left", "hold", "double-tap", "circle-cw"}
            run_cards(trials, "hardware-test-partial", card("FP", [item for item in FAT if item[0] in selected]), streams, identifiers)
            result = "full_raw and partial confirmed by app logs"
        else:
            print("Partial mode was not confirmed; skipping those trials.")
    finally:
        try:
            device.read(device.command("app", "stop", run))
            deadline = time.monotonic() + 6
            while True:
                status, _ = device.status()
                if not any(item.get("run_id") == run and item.get("state") in active for item in status.get("runs") or []):
                    break
                if time.monotonic() >= deadline:
                    raise EvidenceError("Hardware Test run is still active.")
                time.sleep(.2)
        except (EvidenceError, KeyboardInterrupt):
            print("Could not verify Hardware Test stopped. Close the test app before using the speaker normally.")
            raise
    return result


def collect(device, kind, with_app, focused=None):
    print(f"\n=== {'Fat Capsula' if kind == 'fat-capsula' else 'Rockchip Capsula Mini'} ===")
    ready("Get this speaker ready. Close any touch-using app and dismiss any assistant or alert. For track skips, use a quiet playlist with several tracks if available.")
    start, anchor = device.status()
    info = start["device"]
    if PLATFORMS.get(info.get("target_platform")) != kind:
        raise EvidenceError("The connected speaker no longer matches the selected platform.")
    identifiers = [device.serial, *(info.get(key, "") for key in ("device_id", "hardware_serial", "boot_id"))]
    base = audio_state(start)
    print(f"Starting state: {audio_text(base)}. Keep it at a safe listening level; pause or skip any touch if needed.")
    if kind == "fat-capsula":
        print("Leave the physical microphone switch where it is.")
    trials, streams = [], {}
    result = {"platform": kind, "before": public_status(start, identifiers), "clock_start": stamp(anchor),
              "trials": trials, "sources": {}, "run_state": "interrupted"}
    try:
        print("Use short notes such as 'track skipped', 'muted', or 'nothing'. No track names or personal information.")
        print("Use just one finger unless asked otherwise. Wait for the speaker to settle before the next trial.")
        result["media_baseline"] = redact(prompt("Playback available for track-skip tests? [yes/no/unknown] "), identifiers) or None
        logs = Stream(device.shell("exec " + device.command("logs", "-n", "50000", "-timeout", f"{DURATION}s")),
                      lambda pipe, stream: daemon_records(pipe, stream, identifiers, anchor[2]), 20000)
        streams["framework"] = logs
        log_ready = logs.ready.wait(3)
        result["sources"]["framework"] = {"opened": log_ready}
        if not log_ready:
            print("No daemon log records received yet; raw input and your observations may still be useful.")
        try:
            cmd, metadata = device.raw_command(kind)
            raw = Stream(device.binary_shell(cmd), raw_records, 50000)
            streams["evdev"] = raw
            result["sources"]["evdev"] = {**metadata, "opened": raw.ready.wait(3)}
            if not raw.ready.is_set():
                print("The panel could not be opened for raw capture; continuing with logs and observations.")
        except EvidenceError as exc:
            result["sources"]["evdev"] = {"opened": False, "reason": str(exc)}
            print(f"Raw input unavailable: {exc}")
        if focused and kind == "fat-capsula" and ("evdev" not in streams or not streams["evdev"].ready.is_set()
                        or streams["evdev"].closed.is_set()):
            raise EvidenceError("Raw capture did not open; stopping before the physical trials.")
        if kind == "fat-capsula":
            actions = card("F", FAT, ("hold", "circle"))
            if focused:
                selected = {"hold"} if focused == "retest" else {"hold", "circle-cw", "circle-ccw"}
                actions = (trial for trial in actions if trial[1] in selected)
        else:
            actions = card("M", MINI, ("correction-",))
            if focused == "retest":
                selected = {"correction-up-down-fast", "correction-down-up-fast", "correction-three",
                            "centre-up-fast"}
                actions = (trial for trial in actions if trial[1] in selected)
        run_cards(trials, "uncaptured-operator-confirmed", actions, streams, identifiers)
        if with_app and kind == "fat-capsula":
            result["hardware_test"] = hardware_test(device, streams.get("framework"), base, trials, streams, identifiers)
        result["run_state"] = "completed"
    except Finish:
        result["run_state"] = "finished early by operator"
    except KeyboardInterrupt:
        result["run_state"] = "interrupted by operator"
    except (EvidenceError, OSError) as exc:
        result["run_state"] = "collection error"
        result["error"] = redact(str(exc), identifiers)
        print(f"Collection stopped: {result['error']}")
    finally:
        for name, stream in streams.items():
            stream.close()
            source = result["sources"].setdefault(name, {})
            source.update(opened=stream.ready.is_set(), ended_early=stream.ended_early,
                          limit_hit=stream.limit_hit, records=len(stream.records))
            if stream.returncode is not None:
                source["exit_code_before_cleanup"] = stream.returncode
            if source["opened"] and stream.ended_early:
                print(f"{name} capture ended during the session; the ZIP flags it as incomplete.")
            if name == "evdev":
                source["trailing_bytes_at_eof"] = stream.tail_bytes
                source["syn_dropped"] = sum(e["type"] == 0 and e["code"] == 3 for e in stream.records)
        try:
            print(f"Restore the starting state manually: {audio_text(base)}.")
            prompt("Use the normal volume/mute controls, then press Enter to verify. ")
            end, end_anchor = device.status()
            same = end["device"].get("boot_id") == info["boot_id"]
            if not same:
                identifiers.append(end["device"].get("boot_id", ""))
            result["after"] = public_status(end, identifiers)
            result["clock_end"] = stamp(end_anchor)
            result["same_daemon_boot"] = same
            result["audio_baseline_restored"] = audio_state(end) == base if same and base is not None and audio_state(end) is not None else None
            print(f"Ending state: {audio_text(audio_state(end))}. Baseline restored: {result['audio_baseline_restored']}.")
            if result["audio_baseline_restored"] is False:
                print("Volume or mute still differs; restore the starting state using the normal controls.")
        except (Finish, KeyboardInterrupt, EvidenceError):
            result["audio_baseline_restored"] = None
            print("Could not verify restoration; check volume and mute on the speaker.")
    return result, streams


BUNDLE_README = """Capsulad guided touch evidence, schema 1

Each device directory contains session.json (platform, capture modes, start/end audio,
source availability, and numbered trials), framework.jsonl (selected touch/app records),
and evdev.jsonl when the panel could be opened (decoded kernel input_event fields).
Only the listed panel node is read; no PCM, network/config dumps or old log archives.

Physical observation: trials[].observation is what the operator reported. Null means
unknown, not 'nothing happened'. Uncaptured mode is operator-confirmed, not a capture
ownership probe. Hardware Test records are app delivery, not uncaptured behavior.
Framework logs report software decisions, not sound, light, or OEM behavior. Log
absence does not rule out a decision; filtering, queue drops and disconnection are possible.
Raw evdev is digital evidence: use differences in kernel_us for exact same-stream edge
timing. A SYN_DROPPED (type 0, code 3) invalidates continuity across that marker.

All host_*_ms fields use one host monotonic clock. For approximate trial assignment,
compare host_received_ms with trial windows. ADB can buffer input; do not use host
receipt timestamps to calculate kernel gaps. A trial_hint is a best-effort match, omitted
when a record cannot be assigned. For framework logs on the same daemon boot,
map daemon_ms to host time with each clock sample: host_before_ms + (daemon_ms -
daemon_uptime_ms) through host_after_ms + the same delta (plus clock rounding). This
brackets the clock sample, not the physical action. Don't correlate across a reboot.
The press speed in a prompt is a target, not a measurement. Trials marked skipped or
interrupted are not completed repetitions. Baseline verification reads daemon audio
state; it does not measure loudness or mic output.

Retry discards the attempt's captured framework and raw records; the repeated
trial keeps the same ID. It does not undo actions on the speaker.
"""


def label_records(name, records, result):
    windows = [trial for trial in result["trials"] if "host_end_ms" in trial]
    starts = [trial["host_begin_ms"] for trial in windows]
    if name == "framework" and result.get("same_daemon_boot") is not True:
        yield from records
        return
    clock = result["clock_start"]
    for record in records:
        if name == "framework":
            delta = record["daemon_ms"] - clock["daemon_uptime_ms"]
            lower = clock["host_before_ms"] + delta - 2
            upper = clock["host_after_ms"] + delta + 2
        else:
            lower = upper = record["host_received_ms"]
        index = bisect_right(starts, lower) - 1
        if index >= 0 and upper <= windows[index]["host_end_ms"]:
            record = {**record, "trial_hint": windows[index]["id"]}
        yield record


def package(path, sessions):
    with zipfile.ZipFile(path, "x", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("README.txt", BUNDLE_README)
        for directory, result, streams in sessions:
            archive.writestr(f"{directory}/session.json", json.dumps(result, indent=2, ensure_ascii=False) + "\n")
            for name, stream in streams.items():
                with archive.open(f"{directory}/{name}.jsonl", "w") as member:
                    for record in label_records(name, stream.records, result):
                        member.write((json.dumps(record, ensure_ascii=False) + "\n").encode())


def connected(adb):
    try:
        listing = subprocess.run([adb, "devices", "-l"], capture_output=True, text=True, timeout=12)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise EvidenceError("Cannot run ADB. Install Android platform-tools and make sure adb is on PATH.") from exc
    if listing.returncode:
        raise EvidenceError("ADB could not list devices. Check the ADB connection.")
    for line in listing.stdout.splitlines():
        fields = line.split()
        if len(fields) >= 2 and fields[1] == "device":
            transport = next((f.partition(":")[2] for f in fields[2:] if re.fullmatch(r"transport_id:[1-9]\d*", f)), None)
            yield Device(adb, fields[0], transport)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--adb", default="adb", help="path to adb if not on PATH")
    parser.add_argument("--output", type=Path, help="destination ZIP (must not already exist)")
    parser.add_argument("--hardware-test", action="store_true", help="also run the installed Fat Hardware Test app (plays a tone and tests the mic)")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--fat-holds-circles", action="store_true", help="run only Fat centre holds and circles; require raw capture")
    modes.add_argument("--retest", action="store_true", help="run only Mini volume corrections and a centre-based swipe, plus Fat centre holds")
    args = parser.parse_args()
    focused = "retest" if args.retest else "fat-holds-circles" if args.fat_holds_circles else None
    path = args.output or Path(datetime.now(timezone.utc).strftime("touch-evidence-%Y%m%dT%H%M%SZ.zip"))
    if path.exists() or not path.parent.is_dir():
        parser.error("The output ZIP must not exist and its parent directory must exist.")
    sessions, counts = [], {}
    try:
        supported = []
        for device in connected(args.adb):
            try:
                kind = PLATFORMS.get(device.discover())
            except EvidenceError:
                continue
            if kind and (not args.fat_holds_circles or kind == "fat-capsula"):
                supported.append((kind, device))
        supported.sort(key=lambda item: item[0])
        if not supported:
            target = "Fat Capsula" if args.fat_holds_circles else "Fat or Rockchip Mini"
            raise EvidenceError(f"No connected {target} with a reachable capsulad daemon. Connect/authorize ADB and confirm capsulad is already running.")
        for kind, device in supported:
            result, streams = collect(device, kind, args.hardware_test and focused is None, focused)
            counts[kind] = counts.get(kind, 0) + 1
            sessions.append((f"{kind}-{counts[kind]}", result, streams))
            if result["run_state"] != "completed":
                break
    except (Finish, KeyboardInterrupt):
        print("\nFinished early.")
    except (EvidenceError, OSError) as exc:
        print(exc)
    if not sessions:
        return 1
    try:
        package(path, sessions)
    except OSError as exc:
        print(f"Could not write the evidence ZIP: {exc}")
        return 1
    print(f"\nEvidence ZIP: {path}\nReview it for personal information, then attach that one file.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
