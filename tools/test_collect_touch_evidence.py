import importlib.util
import json
import os
from pathlib import Path
import pty
import select
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
import zipfile


COLLECTOR = Path(__file__).with_name("collect-touch-evidence.py")
spec = importlib.util.spec_from_file_location("collect_touch_evidence", COLLECTOR)
collector = importlib.util.module_from_spec(spec)
spec.loader.exec_module(collector)

FAKE_ADB = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import struct
import sys
import time

root = Path(os.environ["FIXTURE_DIR"])
args = sys.argv[1:]

def reply(text, code=0):
    # Old adbd translates text newlines and ignores the remote exit code.
    sys.stdout.buffer.write((text + f"\n__TOUCH_EVIDENCE_RC__{code}\n").replace("\n", "\r\n").encode())

def uptime():
    return time.monotonic_ns() // 1_000_000 - int((root / "epoch").read_text())

def attempts():
    return range(1, 4) if (root / "retry").exists() else range(1, 2)

def wait_for_trial(attempt):
    while not (root / f"touch-{transport}-{attempt}").exists():
        time.sleep(.005)

if args == ["devices", "-l"]:
    print("List of devices attached")
    if not (root / "mini-only").exists():
        print("FAT-SERIAL-TEST\tdevice usb:1 transport_id:10")
    print("192.0.2.2:5555\tdevice transport_id:11")
    print("IGNORED\tunauthorized")
    sys.exit()

assert args[0] == "-t", args
transport, channel, cmd = args[1:]
assert transport in ("10", "11"), args
fat = transport == "10"
if "printf 'CAPSULAD" in cmd:
    if not fat and channel == "exec-out":
        sys.exit(1)
    if not fat:
        assert cmd.startswith("stty raw -echo"), cmd
    sys.stdout.buffer.write(b"CAPSULAD\n\r\x01")
elif "command -v capsulad-cli" in cmd:
    reply("")
elif "-json status" in cmd:
    if fat and "/data/capsdemo/capsulad-cli -data-dir /data/capsdemo" not in cmd:
        reply("not found", 127)
    else:
        reply(json.dumps({
            "device": {"target_platform": 4 if fat else 1, "model": "Test speaker", "daemon_version": "test-version",
                       "device_id": "DEVICE-ID-PRIVATE", "hardware_serial": "FAT-SERIAL-TEST", "boot_id": "TEST-BOOT-ID"},
            "status": {"uptime_ms": uptime()}, "audio": {"master_volume": 0.4},
        }))
elif " logs " in cmd:
    print("1ms  info  input  key center press (stale backlog)", flush=True)
    for attempt in attempts():
        wait_for_trial(attempt)
        stamp = str(uptime()) + "ms"
        print(f"{stamp}  info  unrelated  SSID=PRIVATE_WIFI", flush=True)
        print(f"{stamp}  info  input  panel gesture swipe_right resolved tier=full press_gap={233 + attempt}ms from FAT-SERIAL-TEST 192.0.2.2", flush=True)
        (root / f"sent-log-{transport}-{attempt}").touch()
        if attempt == 2:
            time.sleep(.25)  # a deferred decision arrives after the operator asks to retry
            print(f"{uptime()}ms  info  input  panel gesture swipe_left resolved press_gap=901ms", flush=True)
    if not (root / "disconnect").exists():
        time.sleep(20)
elif "/sys/class/input/" in cmd:
    tag = "hy46xx_ts" if fat else "gpio-keys"
    extra = f"\nevent4 {tag}" if (root / "ambiguous").exists() else "\nevent9 some-other-node"
    reply(f"event7 {tag}" + extra)
elif 'dd if="$p" bs=6 count=1' in cmd:
    sys.stdout.buffer.write(b"\x7fELF\x02\x01")
elif "touch-reader" in cmd:
    assert cmd.endswith("touch-reader /dev/input/event7 1800"), cmd
    assert (channel == "exec-out") if fat else (channel == "shell" and cmd.startswith("stty raw -echo")), args
    sys.stdout.buffer.write(b"READY\n")
    sys.stdout.buffer.flush()
    for attempt in attempts():
        wait_for_trial(attempt)
        record = struct.pack("<qqHHi", 19 + attempt, 10, 3 if fat else 1, 53 if fat else 115, 10 if fat else 1)
        record += struct.pack("<qqHHi", 19 + attempt, 20, 0, 3, 0)
        sys.stdout.buffer.write(record[:5])
        sys.stdout.buffer.flush()
        time.sleep(.02)
        sys.stdout.buffer.write(record[5:])
        sys.stdout.buffer.flush()
        (root / f"sent-evdev-{transport}-{attempt}").touch()
        if attempt == 2:
            time.sleep(.25)
            sys.stdout.buffer.write(struct.pack("<qqHHi", 19 + attempt, 30, 1, 115, 0))
            sys.stdout.buffer.flush()
    time.sleep(20)
else:
    raise SystemExit(f"unexpected ADB command: {args}")
'''


def jsonl(bundle, member):
    return [json.loads(line) for line in bundle.read(member).splitlines()]


class TouchEvidence(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.root = Path(root.name)
        (self.root / "epoch").write_text(str(time.monotonic_ns() // 1_000_000 - 1000))
        self.adb = self.root / "adb"
        self.adb.write_text(FAKE_ADB)
        self.adb.chmod(0o700)
        self.archive = self.root / "evidence.zip"

    def run_session(self, platforms, early=False, retry=False, focused=False, retest=False):
        master, slave = pty.openpty()
        flags = ["--retest"] if retest else ["--fat-holds-circles"] if focused else []
        proc = subprocess.Popen([sys.executable, str(COLLECTOR), "--adb", str(self.adb), "--output", str(self.archive), *flags],
                                stdin=slave, stdout=slave, stderr=slave,
                                env={**os.environ, "FIXTURE_DIR": str(self.root)})
        os.close(slave)
        received = b""

        def reply(prompt, value, touch=None):
            nonlocal received
            marker = prompt.encode()
            deadline = time.monotonic() + 8
            while marker not in received:
                left = deadline - time.monotonic()
                if left <= 0 or not select.select([master], [], [], left)[0]:
                    self.fail(f"missing {prompt!r}, terminal: {received.decode(errors='replace')}")
                try:
                    chunk = os.read(master, 16384)
                except OSError as exc:
                    self.fail(f"collector exited before {prompt!r}: {exc}, terminal: {received.decode(errors='replace')}")
                if not chunk:
                    self.fail(f"collector closed before {prompt!r}, terminal: {received.decode(errors='replace')}")
                received += chunk
            received = received.split(marker, 1)[1]
            if touch is not None:
                send_touch(*touch)
            if value is not None:
                os.write(master, (value + "\n").encode())

        def send_touch(transport, attempt):
            (self.root / f"touch-{transport}-{attempt}").touch()
            streams = ("log",) if (self.root / "ambiguous").exists() else ("log", "evdev")
            markers = [self.root / f"sent-{stream}-{transport}-{attempt}" for stream in streams]
            deadline = time.monotonic() + 8
            while missing := [marker.name for marker in markers if not marker.exists()]:
                if time.monotonic() >= deadline:
                    self.fail(f"fake adb did not send {', '.join(missing)}")
                time.sleep(.005)

        try:
            for fat in platforms:
                reply("[Enter to continue, q to finish]", "")
                reply("Playback available", "yes")
                prefix, transport = ("F", 10) if fat else ("M", 11)
                first = ("F10-1" if fat else "M06-1") if retest else "F10-1" if focused else f"{prefix}01-1"
                reply(f"Do it now — {first}:", "nothing; token=PRIVATE_TOKEN", (transport, 1))
                cards = collector.card("F", collector.FAT, ("hold", "circle")) if fat else collector.card("M", collector.MINI, ("correction-",))
                if retest:
                    ids = {"F10-1", "F10-2"} if fat else {"M06-1", "M06-2", "M09-1", "M09-2", "M12-1", "M12-2", "M13-1"}
                    cards = (trial for trial in cards if trial[0] in ids)
                elif focused:
                    cards = (trial for trial in cards if trial[1] in {"hold", "circle-cw", "circle-ccw"})
                if retry:
                    reply(f"Do it now — {prefix}02-1:", None)
                    reply("[r] Retry", "r", (transport, 2))
                    reply("Attempt discarded.", None)
                    reply(f"Do it now — {prefix}02-1:", "replacement observation", (transport, 3))
                for ident, _, _ in list(cards)[2 if retry else 1:]:
                    reply(f"Do it now — {ident}:", "q" if early else "s")
                    if early:
                        break
                reply("press Enter to verify", "")
            self.assertEqual(proc.wait(timeout=5), 0)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)
            os.close(master)

    def test_both_devices_raw_fallback_trial_labels_and_redaction(self):
        self.run_session([True, False])
        with zipfile.ZipFile(self.archive) as archive:
            for folder, action, kind, key in (("fat-capsula-1", "F01-1", 3, 53), ("rockchip-mini-1", "M01-1", 1, 115)):
                result = json.loads(archive.read(f"{folder}/session.json"))
                self.assertTrue(result["audio_baseline_restored"])
                self.assertEqual(result["run_state"], "completed")
                self.assertEqual(result["trials"][0]["observation"], "nothing; [redacted field]")
                self.assertEqual(result["sources"]["evdev"]["syn_dropped"], 1)
                records = jsonl(archive, f"{folder}/evdev.jsonl")
                self.assertEqual((records[0]["trial_hint"], records[0]["type"], records[0]["code"]), (action, kind, key))
                self.assertEqual(records[1]["kernel_us"] - records[0]["kernel_us"], 10)
                logs = jsonl(archive, f"{folder}/framework.jsonl")
                self.assertEqual(len(logs), 1)
                self.assertLessEqual(result["trials"][0]["host_begin_ms"], logs[0]["host_received_ms"])
                self.assertIn("press_gap=234ms", logs[0]["message"])
            contents = b"".join(archive.read(name) for name in archive.namelist())
            for private in (b"FAT-SERIAL-TEST", b"TEST-BOOT-ID", b"DEVICE-ID-PRIVATE", b"192.0.2.2", b"PRIVATE_WIFI", b"PRIVATE_TOKEN", b"stale backlog"):
                self.assertNotIn(private, contents)

    def test_early_finish_keeps_usable_log_when_raw_node_ambiguous(self):
        for flag in ("mini-only", "ambiguous", "disconnect"):
            (self.root / flag).touch()
        self.run_session([False], early=True)
        with zipfile.ZipFile(self.archive) as archive:
            result = json.loads(archive.read("rockchip-mini-1/session.json"))
            self.assertEqual(result["run_state"], "finished early by operator")
            self.assertEqual(len(result["trials"]), 1)
            self.assertFalse(result["sources"]["evdev"]["opened"])
            self.assertTrue(result["sources"]["framework"]["ended_early"])
            self.assertNotIn("rockchip-mini-1/evdev.jsonl", archive.namelist())
            self.assertEqual(len(jsonl(archive, "rockchip-mini-1/framework.jsonl")), 1)

    def test_retry_repeats_same_step_without_keeping_its_first_attempt(self):
        for flag in ("mini-only", "retry"):
            (self.root / flag).touch()
        self.run_session([False], early=True, retry=True)
        with zipfile.ZipFile(self.archive) as archive:
            folder = "rockchip-mini-1"
            result = json.loads(archive.read(f"{folder}/session.json"))
            self.assertEqual([(t["id"], t["observation"]) for t in result["trials"]],
                             [("M01-1", "nothing; [redacted field]"), ("M02-1", "replacement observation")])
            raw = jsonl(archive, f"{folder}/evdev.jsonl")
            self.assertEqual([(event["kernel_us"], event["trial_hint"]) for event in raw],
                             [(20_000_010, "M01-1"), (20_000_020, "M01-1"), (22_000_010, "M02-1"), (22_000_020, "M02-1")])
            messages = [row["message"] for row in jsonl(archive, f"{folder}/framework.jsonl")]
            self.assertEqual(len(messages), 2)
            self.assertIn("press_gap=234ms", messages[0])
            self.assertIn("press_gap=236ms", messages[1])

    def test_patch_retest_limits_both_devices_to_changed_behaviors(self):
        self.run_session([True, False], retest=True)
        with zipfile.ZipFile(self.archive) as archive:
            for folder, ids in (
                ("fat-capsula-1", ["F10-1", "F10-2"]),
                ("rockchip-mini-1", ["M06-1", "M06-2", "M09-1", "M09-2", "M12-1", "M12-2", "M13-1"]),
            ):
                result = json.loads(archive.read(f"{folder}/session.json"))
                self.assertEqual([trial["id"] for trial in result["trials"]], ids)

    def test_focused_fat_session_skips_mini_and_records_raw_hold(self):
        self.run_session([True], focused=True)
        with zipfile.ZipFile(self.archive) as archive:
            result = json.loads(archive.read("fat-capsula-1/session.json"))
            self.assertEqual([trial["action"] for trial in result["trials"]],
                             ["hold", "hold", "circle-cw", "circle-cw", "circle-ccw", "circle-ccw"])
            events = jsonl(archive, "fat-capsula-1/evdev.jsonl")
            self.assertEqual(events[0]["trial_hint"], "F10-1")

    def test_framework_labels_require_an_unambiguous_clock_window(self):
        session = {
            "trials": [{"id": "T01", "host_begin_ms": 1000, "host_end_ms": 1500}],
            "clock_start": {"host_before_ms": 300, "host_after_ms": 340, "daemon_uptime_ms": 120},
            "same_daemon_boot": True,
        }
        near_boundary, inside = {"daemon_ms": 800}, {"daemon_ms": 1000}
        records = [near_boundary, inside]
        self.assertEqual(list(collector.label_records("framework", records, session)),
                         [near_boundary, {**inside, "trial_hint": "T01"}])
        session["same_daemon_boot"] = False
        self.assertEqual(list(collector.label_records("framework", records, session)), records)

    def test_owned_hardware_test_is_stopped_if_operator_quits(self):
        class AppDevice:
            def __init__(self):
                self.active = False
                self.stopped = None

            def status(self):
                runs = [{"app_id": collector.APP, "state": 2, "run_id": "owned-run"}] if self.active else []
                return {"audio": {}, "runs": runs}, None

            def command(self, *args):
                return args

            def read(self, args):
                if args == ("app", "list"):
                    return collector.APP + " Hardware Test 1.0 native"
                if args == ("app", "start", collector.APP):
                    self.active = True
                    return "run=owned-run invocation=123 spawned=true"
                self.stopped = args
                self.active = False
                return "stop requested: true"

        device = AppDevice()
        log = type("TestLog", (), {"ready": type("Signal", (), {"is_set": lambda _: True})(),
                                    "closed": type("Signal", (), {"is_set": lambda _: False})(), "records": []})()
        with patch.object(collector, "prompt", side_effect=["", "q"]), patch.object(collector, "wait_for_log", return_value=True):
            with self.assertRaises(collector.Finish):
                collector.hardware_test(device, log, {"muted": False}, [], {}, [])
        self.assertEqual(device.stopped, ("app", "stop", "owned-run"))


if __name__ == "__main__":
    unittest.main()
