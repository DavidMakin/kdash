#!/usr/bin/env python3
"""Regenerate docs/screenshots from the demo clusters.

Run from the repository root:  uv run --with pyte --with pillow docs/demo/capture.py
Needs Go (for the demo server and freeze) and a built ./kdash (make build).
"""
import fcntl, os, pathlib, pty, select, struct, subprocess, tempfile, termios, time

import pyte
from PIL import Image

ROWS, COLS = 36, 132
OUT = pathlib.Path("docs/screenshots")
NAMED = {"black": 0, "red": 1, "green": 2, "brown": 3, "blue": 4, "magenta": 5, "cyan": 6, "white": 7}

DESCRIBE = """Name:             checkout-7c9d8f6b5-x2k8p
Namespace:        payments-prod
Node:             node-7/10.0.4.17
Start Time:       Thu, 24 Dec 2026 13:02:11 +0000
Labels:           app=checkout
                  pod-template-hash=7c9d8f6b5
Status:           Running
Controlled By:    ReplicaSet/checkout-7c9d8f6b5
Containers:
  app:
    Image:          registry.example.com/payments/checkout:2026.12.24-1
    State:          Waiting
      Reason:       CrashLoopBackOff
    Last State:     Terminated
      Reason:       Error
      Exit Code:    1
    Ready:          False
    Restart Count:  14
    Limits:
      memory:  1Gi
    Liveness:   http-get http://:8080/healthz delay=5s timeout=2s period=10s
Conditions:
  Type              Status
  Ready             False
  ContainersReady   False
Events:
  Type     Reason   Age                  From     Message
  ----     ------   ----                 ----     -------
  Normal   Pulled   4m (x15 over 58m)    kubelet  Container image already present on machine
  Warning  BackOff  20s (x212 over 57m)  kubelet  Back-off restarting failed container app in pod checkout-7c9d8f6b5-x2k8p
"""


def colour(value, base):
    if value == "default":
        return []
    if value in NAMED:
        return [base + NAMED[value]]
    if value.startswith("bright") and value[6:] in NAMED:
        return [base + 60 + NAMED[value[6:]]]
    return [base + 8, 2, int(value[0:2], 16), int(value[2:4], 16), int(value[4:6], 16)]


def ansi(screen):
    lines = []
    for y in range(screen.lines):
        row, last = [], None
        for x in range(screen.columns):
            c = screen.buffer[y][x]
            codes = [0] + colour(c.fg, 30) + colour(c.bg, 40)
            codes += [n for n, on in ((1, c.bold), (4, c.underscore), (7, c.reverse), (9, c.strikethrough)) if on]
            if codes != last:
                row.append("\x1b[" + ";".join(map(str, codes)) + "m")
                last = codes
            row.append(c.data)
        lines.append("".join(row).rstrip() + "\x1b[0m")
    return "\n".join(lines) + "\n"


def main():
    work = pathlib.Path(tempfile.mkdtemp(prefix="kdash-demo-"))
    (work / "bin").mkdir()
    (work / "describe.txt").write_text(DESCRIBE)
    (work / "bin" / "kubectl").write_text(f"#!/bin/sh\ncat {work}/describe.txt\n")
    (work / "bin" / "kubectl").chmod(0o755)
    # Built first and run directly: terminating `go run` would leave the server it started behind.
    subprocess.run(["go", "build", "-o", str(work / "demo"), "./docs/demo"], check=True)
    server = subprocess.Popen([str(work / "demo"), "-kubeconfig", str(work / "kubeconfig")], stderr=subprocess.DEVNULL)
    pid = 0
    try:
        while not (work / "kubeconfig").exists():
            time.sleep(0.2)
        env = dict(os.environ, KUBECONFIG=str(work / "kubeconfig"), XDG_CONFIG_HOME=str(work / "config"),
                   PATH=f"{work}/bin:{os.environ['PATH']}", TERM="xterm-256color", COLORTERM="truecolor")
        screen = pyte.Screen(COLS, ROWS)
        stream = pyte.ByteStream(screen)
        pid, fd = pty.fork()
        if pid == 0:
            os.execve("./kdash", ["kdash", "-n", "5s", "-theme", "dracula"], env)
        fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))

        def pump(seconds):
            end = time.time() + seconds
            while time.time() < end:
                if select.select([fd], [], [], 0.1)[0]:
                    try:
                        stream.feed(os.read(fd, 65536))
                    except OSError:  # kdash has quit
                        return

        def keys(text, wait=0.5):
            for key in text:
                os.write(fd, key.encode())
                pump(0.15)
            pump(wait)

        def shot(name):
            # pyte lacks some of the erase sequences Bubble Tea uses to update a screen in place, which leaves
            # old text behind. A resize makes kdash repaint everything, here onto an emptied screen.
            fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS - 1, 0, 0))
            pump(0.4)
            screen.reset()
            fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
            pump(0.8)
            source = work / f"{name}.ansi"
            source.write_text(ansi(screen))
            subprocess.run(["go", "run", "github.com/charmbracelet/freeze@latest", str(source), "--language", "ansi", "--output", str(OUT / f"{name}.png"),
                            "--background", "#282a36", "--padding", "24", "--window", "--border.radius", "8", "--font.size", "14"],
                           check=True, env=dict(os.environ, GOFLAGS="-mod=mod"), stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL)
            # freeze renders at four times the size a README needs.
            image = Image.open(OUT / f"{name}.png")
            image.resize((1800, image.height * 1800 // image.width), Image.LANCZOS).convert("P", palette=Image.ADAPTIVE).save(OUT / f"{name}.png", optimize=True)
            print("wrote", OUT / f"{name}.png")

        # Long enough for a few refreshes, so the history has bars and one issue is marked new.
        pump(27)
        shot("dashboard")
        keys("/checkout\r")
        keys("j\r", 2)
        keys("/backoff\r")
        shot("issue")
        keys("\x1b\x1b\x1b")
        keys("?")
        shot("keys")
        keys("xq", 1)
    finally:
        server.terminate()
        if pid:
            try:
                os.kill(pid, 15)
            except ProcessLookupError:
                pass


if __name__ == "__main__":
    main()
