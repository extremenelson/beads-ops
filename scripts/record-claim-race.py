#!/usr/bin/env python3
"""Record the README's claim race as an animated SVG.

    python3 scripts/record-claim-race.py          # writes docs/assets/claim-race.svg
    python3 scripts/record-claim-race.py out.svg  # writes out.svg

Two clones of a throwaway ledger claim one bead at the same moment, through a
bare git repo on this machine. The loser then claims the bead bops offers it.
Every line in the panes under a prompt is what bops printed on a terminal,
unedited; only the timing and colors are this script's. It fails, and writes
nothing, unless exactly one clone wins.

Needs bops, bd and git on PATH, and Python 3.10 or later. It runs with its own
HOME, so your name, git config and paths stay out of the picture.
"""
import json
import os
import pty
import subprocess
import sys
import tempfile
import threading
from html import escape
from pathlib import Path

OUT = Path(__file__).resolve().parent.parent / "docs/assets/claim-race.svg"
BEADS = [
    ("Add a --verbose flag", "task", "1", "bops --verbose prints each bd call"),
    ("Fix the date parser", "bug", "2", "ISO dates with an offset parse"),
]
PANES = [("laptop", "alice"), ("server", "bob")]


def environment(home, actor):
    # Only what the tools need: nothing from the caller's own setup.
    return {
        "PATH": os.environ["PATH"],
        "HOME": str(home),
        "TERM": "dumb",
        "LANG": "en_US.UTF-8",
        "BEADS_ACTOR": actor,
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": actor,
        "GIT_AUTHOR_EMAIL": f"{actor}@example.com",
        "GIT_COMMITTER_NAME": actor,
        "GIT_COMMITTER_EMAIL": f"{actor}@example.com",
    }


def run(cwd, env, *args):
    done = subprocess.run(args, cwd=cwd, env=env, capture_output=True, text=True, timeout=120)
    if done.returncode != 0:
        sys.exit(f"{' '.join(args)}: exit {done.returncode}\n{done.stdout}{done.stderr}")
    return done.stdout


def on_terminal(cwd, env, command):
    """Run a shell command on a pseudo-terminal and return the lines it prints."""
    parent, child = pty.openpty()
    proc = subprocess.Popen(
        ["sh", "-c", command], cwd=cwd, env=env,
        stdin=subprocess.DEVNULL, stdout=child, stderr=child,
    )
    os.close(child)
    data = b""
    while True:
        try:
            chunk = os.read(parent, 4096)
        except OSError:  # Linux reports the closed terminal as an error
            break
        if not chunk:
            break
        data += chunk
    os.close(parent)
    proc.wait()
    return data.decode().replace("\r\n", "\n").splitlines()


def value(lines, key):
    return next((x.split("=", 1)[1] for x in lines if x.startswith(key + "=")), "")


def claim(bead):
    return f'bops claim {bead}; echo "exit=$?"'


def record(root):
    home = root / "home"
    home.mkdir()
    env = {name: environment(home, actor) for name, actor in PANES}
    first, second = root / "laptop", root / "server"
    e = env["laptop"]

    run(root, e, "git", "init", "-q", "--bare", "-b", "main", "origin.git")
    run(root, e, "git", "clone", "-q", "origin.git", "laptop")
    run(first, e, "git", "checkout", "-q", "-B", "main")
    run(first, e, "git", "commit", "-q", "--allow-empty", "-m", "init")
    run(first, e, "git", "push", "-q", "origin", "main")
    run(first, e, "bd", "init", "--prefix", "demo")
    run(first, e, "git", "push", "-q", "origin", "main")
    ids = []
    for title, kind, priority, acceptance in BEADS:
        made = run(first, e, "bd", "create", title, "-t", kind, "-p", priority,
                   "--acceptance", acceptance, "--json")
        made = json.loads(made)
        ids.append(made.get("data", made)["id"])
    run(first, e, "bd", "dolt", "push")
    run(root, env["server"], "git", "clone", "-q", "origin.git", "server")
    run(second, env["server"], "bd", "bootstrap", "--yes")

    screens = {name: [] for name, _ in PANES}
    start = threading.Barrier(len(PANES))

    def race(name):
        start.wait()
        lines = on_terminal(root / name, env[name], claim(ids[0]))
        screens[name].append((claim(ids[0]), lines))

    threads = [threading.Thread(target=race, args=(name,)) for name, _ in PANES]
    for t in threads:
        t.start()
    for t in threads:
        t.join()

    outcomes = {name: value(screens[name][0][1], "outcome") for name in screens}
    if sorted(outcomes.values()) != ["claimed", "lost"]:
        sys.exit(f"expected one claimed and one lost, got {outcomes}\n{screens}")
    loser = next(name for name, outcome in outcomes.items() if outcome == "lost")
    offered = value(screens[loser][0][1], "next_candidate")
    if offered != ids[1]:
        sys.exit(f"expected {loser} to be offered {ids[1]}, got {offered!r}")
    lines = on_terminal(root / loser, env[loser], claim(offered))
    if value(lines, "outcome") != "claimed":
        sys.exit(f"{loser} could not claim {offered}: {lines}")
    screens[loser].append((claim(offered), lines))
    return screens


# Drawing. Everything is visible by default and the animation only delays it,
# so a viewer without animation, or with reduced motion, sees the final screen.
PANE_W, GAP, PAD, LINE, TOP = 436, 16, 16, 21, 62
COLORS = {"claimed": "#7ee787", "lost": "#ffa657", "next_candidate": "#79c0ff"}


def color(line):
    if line.startswith("next_candidate="):
        return COLORS["next_candidate"]
    if line.startswith("outcome="):
        return COLORS.get(line.split("=", 1)[1], "#c9d1d9")
    return "#c9d1d9"


def draw(screens):
    rows = max(sum(1 + len(lines) for _, lines in s) + len(s) - 1 for s in screens.values())
    width = PANE_W * 2 + GAP
    height = TOP + rows * LINE + PAD - 6
    out = [
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" '
        f'width="{width}" height="{height}" role="img" aria-labelledby="t">',
        '<title id="t">Two clones claim one bead at the same moment. One gets it. '
        "The other is told it lost and claims the next free bead instead.</title>",
        "<!-- Written by scripts/record-claim-race.py. Run it again; don't edit this. -->",
        "<style>",
        "text{font:13px ui-monospace,SFMono-Regular,Menlo,Consolas,'DejaVu Sans Mono',monospace;"
        "white-space:pre}",
        "@media (prefers-reduced-motion:no-preference){.s{animation:show .15s backwards}}",
        "@keyframes show{from{opacity:0}to{opacity:1}}",
        "</style>",
    ]
    for i, (name, actor) in enumerate(PANES):
        x = i * (PANE_W + GAP)
        out.append(f'<rect x="{x + .5}" y=".5" width="{PANE_W - 1}" height="{height - 1}" rx="8" '
                   'fill="#0d1117" stroke="#30363d"/>')
        out.append(f'<text x="{x + PAD}" y="27" fill="#8b949e">{actor}@{name}</text>')
        out.append(f'<path d="M{x + .5} 40.5h{PANE_W - 1}" stroke="#30363d"/>')
        y, at = TOP, 0.8
        for n, (command, lines) in enumerate(screens[name]):
            if n:
                y += LINE
                at += 2.5
            out.append(f'<text class="s" x="{x + PAD}" y="{y}" fill="#f0f6fc" '
                       f'style="animation-delay:{at:.2f}s">'
                       f'<tspan fill="#8b949e">$ </tspan>{escape(command)}</text>')
            y += LINE
            at += 1.2
            for line in lines:
                out.append(f'<text class="s" x="{x + PAD}" y="{y}" fill="{color(line)}" '
                           f'style="animation-delay:{at:.2f}s">{escape(line)}</text>')
                y += LINE
                at += 0.06
    out.append("</svg>")
    return "\n".join(out) + "\n"


def main():
    # bd can leave a process writing for a moment, so cleanup must not fail the run.
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        screens = record(Path(tmp).resolve())
        svg = draw(screens)
        for private in (tmp, str(Path.home())):
            if private in svg:
                sys.exit(f"the recording contains a local path: {private}")
    out = Path(sys.argv[1]) if len(sys.argv) > 1 else OUT
    out.write_text(svg)
    print(out)


if __name__ == "__main__":
    main()
