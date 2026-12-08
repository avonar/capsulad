#!/usr/bin/env python3
"""Live raw touch plot for a Fat Capsula over adb.

Reads /dev/input/event0 (hy46xx_ts) read-only over an adb shell PTY in raw
mode, decodes 24-byte aarch64 input_event records and plots active MT
protocol-B contacts. It never grabs the node and removes its device-side
reader on quit.

Run with a Python that has Tk:
    python3 tools/fat-touch-plot.py -s <adb-serial>
"""

import argparse
import os
import queue
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import tkinter as tk

RECORD = struct.Struct("<qqHHi")
REMOTE_PIDFILE = "/data/local/tmp/fat-touch-plot.pid"
EV_SYN, EV_KEY, EV_ABS = 0, 1, 3
SYN_REPORT, SYN_DROPPED = 0, 3
BTN_TOUCH = 330
ABS_MT_SLOT = 47
ABS_MT_TOUCH_MAJOR = 48
ABS_MT_POSITION_X = 53
ABS_MT_POSITION_Y = 54
ABS_MT_TRACKING_ID = 57

NAMES = {
    EV_SYN: "SYN",
    EV_KEY: "KEY",
    EV_ABS: "ABS",
    ABS_MT_SLOT: "SLOT",
    ABS_MT_TOUCH_MAJOR: "TOUCH_MAJOR",
    ABS_MT_POSITION_X: "POSITION_X",
    ABS_MT_POSITION_Y: "POSITION_Y",
    ABS_MT_TRACKING_ID: "TRACKING_ID",
    BTN_TOUCH: "BTN_TOUCH",
}


class TouchState:
    def __init__(self, max_x=550, max_y=550):
        self.max_x = max_x
        self.max_y = max_y
        self.slot = 0
        self.slots = {}
        self.dirty = False
        self.count = 0
        self.dropped = 0
        self.last = ""

    def _slot(self):
        return self.slots.setdefault(
            self.slot, {"x": None, "y": None, "tid": None, "major": None}
        )

    def feed_event(self, sec, usec, etype, code, value):
        self.count += 1
        name = NAMES.get(code, str(code))
        self.last = f"{etype}:{name}={value}"
        if etype == EV_SYN and code == SYN_DROPPED:
            self.dropped += 1
            self.slots.clear()
            self.dirty = True
            return
        if etype == EV_SYN and code == SYN_REPORT:
            self.dirty = True
            return
        if etype == EV_ABS:
            if code == ABS_MT_SLOT:
                self.slot = value
            elif code == ABS_MT_TRACKING_ID:
                if value == -1:
                    self.slots.pop(self.slot, None)
                    self.dirty = True
                else:
                    self._slot()["tid"] = value
            elif code == ABS_MT_POSITION_X:
                self._slot()["x"] = value
            elif code == ABS_MT_POSITION_Y:
                self._slot()["y"] = value
            elif code == ABS_MT_TOUCH_MAJOR:
                self._slot()["major"] = value

    def contacts(self):
        out = []
        for slot, s in sorted(self.slots.items()):
            if s["x"] is not None and s["y"] is not None:
                out.append((slot, s["x"], s["y"], s["tid"], s["major"]))
        return out

    def to_panel(self, x, y, invert):
        nx = y / self.max_y
        ny = 1.0 - x / self.max_x
        if invert:
            nx, ny = 1.0 - nx, 1.0 - ny
        return nx, ny


def reader_thread(proc, out_queue, state_lock, state):
    fd = proc.stdout
    buf = bytearray()
    while True:
        chunk = os.read(fd.fileno(), 4096)
        if not chunk:
            break
        buf.extend(chunk)
        while len(buf) >= RECORD.size:
            rec = bytes(buf[: RECORD.size])
            del buf[: RECORD.size]
            sec, usec, etype, code, value = RECORD.unpack(rec)
            with state_lock:
                state.feed_event(sec, usec, etype, code, value)
                if state.dirty and etype == EV_SYN and code == SYN_REPORT:
                    state.dirty = False
                    snap = state.contacts()
                    try:
                        out_queue.put_nowait(("contacts", snap))
                    except queue.Full:
                        try:
                            out_queue.get_nowait()
                        except queue.Empty:
                            pass
                        out_queue.put_nowait(("contacts", snap))
    rc = proc.wait()
    err = ""
    try:
        proc._stderr_file.seek(0)
        err = proc._stderr_file.read().decode("utf-8", "replace").strip()
    except Exception:
        pass
    out_queue.put(("ended", (rc, err)))


class App:
    def __init__(self, root, args, state, state_lock, out_queue):
        self.root = root
        self.args = args
        self.state = state
        self.state_lock = state_lock
        self.queue = out_queue
        self.size = args.size
        self.margin = 30
        self.colors = [
            "#ff4d4d", "#4dff88", "#4db8ff", "#ffd24d",
            "#c04dff", "#4dfff0", "#ff9f4d", "#b3ff4d",
        ]
        self.last_count = 0
        self.last_t = time.monotonic()
        self.rate = 0.0
        self.proc = None

        root.title("Fat Capsula raw touch")
        root.configure(bg="#191919")
        self.canvas = tk.Canvas(
            root, width=args.size, height=args.size,
            bg="#101010", highlightthickness=0,
        )
        self.canvas.pack(padx=8, pady=(8, 4))
        self.status = tk.Label(
            root, text="connecting...", anchor="w", justify="left",
            bg="#191919", fg="#d0d0d0", font=("Menlo", 11),
        )
        self.status.pack(fill="x", padx=10, pady=(0, 8))

        self.draw_static()
        root.bind("<Escape>", lambda e: self.close())
        root.bind("q", lambda e: self.close())
        root.protocol("WM_DELETE_WINDOW", self.close)
        self.start_capture()
        self.tick()

    def draw_static(self):
        c = self.canvas
        m, s = self.margin, self.size
        c.create_rectangle(m, m, s - m, s - m, outline="#555", width=2)
        steps = 10
        for i in range(1, steps):
            p = m + (s - 2 * m) * i / steps
            c.create_line(p, m, p, s - m, fill="#242424")
            c.create_line(m, p, s - m, p, fill="#242424")
        c.create_line(m, s // 2, s - m, s // 2, fill="#333")
        c.create_line(s // 2, m, s // 2, s - m, fill="#333")
        c.create_text(
            m + 6, m + 6, anchor="nw", fill="#888",
            text=f"{self.state.max_x} x {self.state.max_y} raw",
            font=("Menlo", 10),
        )
        c.create_text(
            s - m - 6, m + 6, anchor="ne", fill="#888",
            text="x=rawY  y=1-rawX", font=("Menlo", 10),
        )

    def start_capture(self):
        if not shutil.which("adb"):
            self.status.config(text="adb not found in PATH", fg="#ff6b6b")
            return
        cmd = ["adb"]
        if self.args.serial:
            cmd += ["-s", self.args.serial]
        remote = (
            f"echo $$ > {REMOTE_PIDFILE}; stty raw -echo; exec cat {self.args.node}"
        )
        cmd += ["shell", remote]
        try:
            stderr_file = tempfile.TemporaryFile()
            self.proc = subprocess.Popen(
                cmd, stdout=subprocess.PIPE, stderr=stderr_file,
                bufsize=0,
            )
            self.proc._stderr_file = stderr_file
        except OSError as exc:
            self.status.config(text=f"cannot start adb: {exc}", fg="#ff6b6b")
            return
        threading.Thread(
            target=reader_thread,
            args=(self.proc, self.queue, self.state_lock, self.state),
            daemon=True,
        ).start()

    def tick(self):
        self.poll()
        self.update_status()
        self.root.after(33, self.tick)

    def poll(self):
        latest = None
        ended = None
        while True:
            try:
                kind, payload = self.queue.get_nowait()
            except queue.Empty:
                break
            if kind == "contacts":
                latest = payload
            elif kind == "ended":
                ended = payload
        if latest is not None:
            self.render(latest)
        if ended is not None:
            rc, err = ended
            msg = f"capture ended (adb exit {rc})"
            if err:
                msg += f": {err.splitlines()[-1]}"
            self.status.config(text=msg, fg="#ff6b6b")

    def render(self, contacts):
        c = self.canvas
        c.delete("contact")
        m, s = self.margin, self.size
        span = s - 2 * m
        for slot, rx, ry, tid, major in contacts:
            nx, ny = self.state.to_panel(rx, ry, self.args.invert)
            px = m + nx * span
            py = m + ny * span
            radius = 16
            if major is not None:
                radius = max(6, min(40, 6 + int(major) / 8))
            color = self.colors[slot % len(self.colors)]
            c.create_oval(
                px - radius, py - radius, px + radius, py + radius,
                outline=color, width=3, tags="contact",
            )
            c.create_line(px - 5, py, px + 5, py, fill=color, tags="contact")
            c.create_line(px, py - 5, px, py + 5, fill=color, tags="contact")
            c.create_text(
                px, py - radius - 12, fill=color, tags="contact",
                text=f"s{slot} {rx},{ry}",
                font=("Menlo", 10),
            )
        self.root.title(
            f"Fat Capsula raw touch - {len(contacts)} contact(s)"
        )

    def update_status(self):
        now = time.monotonic()
        with self.state_lock:
            count = self.state.count
            dropped = self.state.dropped
            last = self.state.last
        dt = now - self.last_t
        if dt >= 0.5:
            self.rate = (count - self.last_count) / dt
            self.last_count = count
            self.last_t = now
        if "capture ended" in self.status.cget("text"):
            return
        serial = self.args.serial or "default"
        self.status.config(
            text=(
                f"device {serial}  node {self.args.node}  "
                f"events {count}  {self.rate:5.1f}/s  dropped {dropped}\n"
                f"last {last}"
            ),
            fg="#d0d0d0",
        )

    def close(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        cleanup = (
            f"[ -f {REMOTE_PIDFILE} ] && kill $(cat {REMOTE_PIDFILE}) 2>/dev/null; "
            f"rm -f {REMOTE_PIDFILE}"
        )
        cmd = ["adb"]
        if self.args.serial:
            cmd += ["-s", self.args.serial]
        cmd += ["shell", cleanup]
        try:
            subprocess.run(
                cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                timeout=3,
            )
        except Exception:
            pass
        self.root.destroy()


def parse_args(argv):
    p = argparse.ArgumentParser(
        description="Live raw touch plot from a Fat Capsula over adb."
    )
    p.add_argument("-s", "--serial", help="adb serial (default: only device)")
    p.add_argument("--node", default="/dev/input/event0")
    p.add_argument("--max-x", type=int, default=550)
    p.add_argument("--max-y", type=int, default=550)
    p.add_argument("--size", type=int, default=600, help="canvas side in px")
    p.add_argument(
        "--invert", action="store_true",
        help="flip the profile transform for debugging",
    )
    return p.parse_args(argv)


def main(argv=None):
    args = parse_args(argv)
    state = TouchState(max_x=args.max_x, max_y=args.max_y)
    state_lock = threading.Lock()
    out_queue = queue.Queue(maxsize=64)
    root = tk.Tk()
    App(root, args, state, state_lock, out_queue)
    try:
        root.mainloop()
    except KeyboardInterrupt:
        root.destroy()


if __name__ == "__main__":
    main()
