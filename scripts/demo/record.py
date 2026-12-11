"""Drive the real soldierdb binary in a pty, type a demo at human pace, and
record every output chunk with its timestamp to a JSON cast file.

Usage: record.py OUT.json DEMO.db [SOLDIERDB_BINARY]

HOME is pointed at the database's directory so the banner shows ~/DEMO.db
rather than a real home path. Render the result with render.py, or run
`make demo-video`."""
import codecs, fcntl, json, os, pty, select, struct, sys, termios, time

COLS, ROWS = 96, 26
OUT = sys.argv[1]
DB = os.path.abspath(sys.argv[2])
BIN = os.path.abspath(sys.argv[3]) if len(sys.argv) > 3 else "soldierdb"

# (text to type, pause after the output settles, in seconds)
SCRIPT = [
    ("CREATE TABLE soldiers (id INTEGER PRIMARY KEY, name TEXT, rank TEXT, years INTEGER);", 0.9),
    ("INSERT INTO soldiers VALUES (1, 'Ada', 'Captain', 12), (2, 'Grace', 'Major', 15),", 0.15),
    ("  (3, 'Alan', 'Sergeant', 7), (4, 'Linus', 'Private', 2);", 0.9),
    ("SELECT name, rank, years FROM soldiers WHERE years > 5 ORDER BY years DESC;", 1.8),
    ("BEGIN;", 0.6),
    ("UPDATE soldiers SET rank = 'Colonel' WHERE id = 2;", 0.6),
    ("COMMIT;", 1.0),
    ("SELECT name, rank FROM soldiers WHERE id = 2;", 1.8),
    ("\\about", 3.5),
    ("\\q", 1.5),
]

env = dict(os.environ, TERM="xterm-256color", COLORTERM="truecolor",
           TERM_PROGRAM="iTerm.app", SOLDIERDB_THEME="dark", SOLDIERDB_IMAGES="iterm",
           HOME=os.path.dirname(DB))
env.pop("TMUX", None)

pid, fd = pty.fork()
if pid == 0:
    os.execvpe(BIN, [BIN, "-db", DB], env)

fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
start = time.monotonic()
events = []
dec = codecs.getincrementaldecoder("utf-8")("replace")


def pump(quiet, limit=20.0):
    """Read output until it has been quiet for `quiet` seconds."""
    last = time.monotonic()
    end = last + limit
    while time.monotonic() < end:
        r, _, _ = select.select([fd], [], [], 0.02)
        if r:
            try:
                data = os.read(fd, 65536)
            except OSError:
                return False
            if not data:
                return False
            events.append([time.monotonic() - start, dec.decode(data)])
            last = time.monotonic()
        elif time.monotonic() - last >= quiet:
            return True
    return True


def drain():
    while select.select([fd], [], [], 0)[0]:
        data = os.read(fd, 65536)
        if not data:
            return
        events.append([time.monotonic() - start, dec.decode(data)])


pump(1.6)  # boot sequence, then hold on the settled banner
for text, pause in SCRIPT:
    time.sleep(0.35)
    for ch in text:
        os.write(fd, ch.encode())
        time.sleep(0.028 if ch != " " else 0.05)
        drain()
    time.sleep(0.25)
    os.write(fd, b"\r")
    if not pump(pause):
        break
pump(0.5, 2.0)
events.append([time.monotonic() - start + 1.2, ""])  # hold the last frame
json.dump({"cols": COLS, "rows": ROWS, "events": events}, open(OUT, "w"))
print(f"{len(events)} chunks, {events[-1][0]:.1f}s")
