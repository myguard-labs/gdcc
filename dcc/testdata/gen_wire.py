#!/usr/bin/env python3
"""Record what the real dccproc sends and what the real dccd answers, for TestWirePackets.

A relay between dccproc and a private dccd writes one line per exchange to wire.tsv:

    name  mail  op  client-id  password  targets  request  answer  counts

request and answer are whole UDP packets in hex; counts is the X-DCC header that
dccproc made from the answer. Run it in a container without network, from this
directory, with DCC_SRC pointing to a built DCC 2.3.169 source tree:

    DCC_SRC=/path/to/dcc-2.3.169 python3 gen_wire.py
"""
import os
import re
import socket
import subprocess
import tempfile
import threading
import time

SRC = os.environ["DCC_SRC"]
SERVER, RELAY = 6277, 6278
REJECT = 67  # dccproc: the message is bulk
OPS = {2: "report", 3: "query"}
SHORT, LONG = (32768, "clientpass"), (40000, "a-password-of-more-than-16-ch")
ANON = (1, "")

SCENARIOS = [  # name, mail, client, dccproc arguments
    ("query-anonymous", "english_long.eml", ANON, ["-Q"]),
    ("report-one", "english_long.eml", SHORT, ["-t", "1"]),
    ("report-five", "english_long.eml", SHORT, ["-t", "5"]),
    ("query-after-reports", "english_long.eml", LONG, ["-Q"]),
    ("report-many", "english_long.eml", LONG, ["-t", "many"]),
    ("query-many", "english_long.eml", ANON, ["-Q"]),
    ("report-anonymous", "recv1.eml", ANON, ["-t", "2"]),
    ("query-received", "recv1.eml", SHORT, ["-Q"]),
    ("query-whitelisted", "html1.eml", SHORT, ["-Q"]),
]


def relay(sock, log):
    """Pass packets on to dccd one at a time, and its answer back."""
    up = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    up.settimeout(2)
    while True:
        req, client = sock.recvfrom(4096)
        up.sendto(req, ("127.0.0.1", SERVER))
        try:
            ans = up.recv(4096)
        except TimeoutError:
            continue
        if req[3] in OPS:
            log.append((req, ans))
        sock.sendto(ans, client)


def run(*cmd):
    res = subprocess.run([str(c) for c in cmd], capture_output=True, text=True)
    if res.returncode not in (0, REJECT):
        raise SystemExit(f"{cmd}: {res}")
    return res


def main():
    rows, log = [], []
    with tempfile.TemporaryDirectory() as srv, tempfile.TemporaryDirectory() as home:
        with open(f"{srv}/ids", "w", opener=lambda p, f: os.open(p, f, 0o600)) as f:
            f.write("100 serverpass\n%d %s\n%d %s\n" % (SHORT + LONG))
        for name, text in {"flod": "", "whitelist": "ok From: news@list.example\n"}.items():
            with open(f"{srv}/{name}", "w") as f:
                f.write(text)
        run(f"{SRC}/dbclean/dbclean", "-h", srv, "-i", 100, "-N")
        dccd = subprocess.Popen([f"{SRC}/dccd/dccd", "-h", srv, "-i", "100", "-n", "test", "-b", "-a", f"127.0.0.1,{SERVER}"])
        try:
            time.sleep(2)
            sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            sock.bind(("127.0.0.1", RELAY))
            threading.Thread(target=relay, args=(sock, log), daemon=True).start()
            for name, mail, (cid, pw), args in SCENARIOS:
                for old in os.listdir(home):
                    os.remove(f"{home}/{old}")
                who = f"{cid} {pw}" if pw else "anon"
                run(f"{SRC}/cdcc/cdcc", "-q", "-h", home, f"new map; add 127.0.0.1,{RELAY} RTT+0 {who}")
                log.clear()
                out = run(f"{SRC}/dccproc/dccproc", "-h", home, "-H", *args, "-i", f"corpus/{mail}")
                assert len(log) == 1, (name, len(log), out)
                req, ans = log[0]
                counts = re.search(r"X-DCC-\S+: [^;]*;\s*(.*)", out.stdout, re.S).group(1)
                rows.append([name, mail, OPS[req[3]], str(cid), pw, str(int.from_bytes(req[24:28], "big")),
                             req.hex(), ans.hex(), " ".join(counts.split())])
        finally:
            dccd.terminate()
            subprocess.run(["pkill", "-f", srv], check=False)
    with open("wire.tsv", "w") as f:
        f.writelines("\t".join(r) + "\n" for r in rows)
    print(f"wrote {len(rows)} exchanges")


if __name__ == "__main__":
    main()
