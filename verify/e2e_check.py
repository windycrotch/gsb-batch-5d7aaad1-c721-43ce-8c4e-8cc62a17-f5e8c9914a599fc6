#!/usr/bin/env python3
"""End-to-end local sample for the Kache write -> persistence -> restart chain.

Drives a *real built kache binary* over TCP (RESP) and HTTP:

  1. writes TTL keys through both entries (relative EX, absolute PXAT, HTTP
     query/envelope TTL, MULTI/EXEC with EX);
  2. lets short-lived keys expire;
  3. triggers BGREWRITEAOF while concurrent writers keep arriving;
  4. gracefully stops the process (SIGTERM on POSIX, CTRL_BREAK on Windows)
     and restarts it against the same data directory;
  5. checks values, exact TTL deadlines and that expired keys stay dead and
     every rewrite-window key survived;
  6. during a final shutdown, verifies new TCP connections are refused while
     an in-flight DEBUG SLEEP request still gets its reply.

Only the Python standard library is used. Exit code 0 means every check passed.

Usage:
    python verify/e2e_check.py --exe verify/run/kache-e2e.exe \
        --workdir verify/run
"""

import argparse
import json
import os
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

RESP_CRLF = b"\r\n"


# ----------------------------- minimal RESP -----------------------------

def resp_encode(cmd):
    out = [b"*" + str(len(cmd)).encode() + RESP_CRLF]
    for arg in cmd:
        b = arg.encode("utf-8") if isinstance(arg, str) else arg
        out.append(b"$" + str(len(b)).encode() + RESP_CRLF)
        out.append(b)
        out.append(RESP_CRLF)
    return b"".join(out)


class RESPReader:
    def __init__(self, sock):
        self.sock = sock
        self.buf = b""

    def _read_line(self):
        while b"\r\n" not in self.buf:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise EOFError("connection closed while reading line")
            self.buf += chunk
        line, self.buf = self.buf.split(b"\r\n", 1)
        return line

    def _read_n(self, n):
        while len(self.buf) < n:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise EOFError("connection closed while reading body")
            self.buf += chunk
        data, self.buf = self.buf[:n], self.buf[n:]
        return data

    def read(self):
        line = self._read_line()
        if not line:
            raise ValueError("empty RESP type line")
        typ = chr(line[0])
        payload = line[1:]
        if typ == "+":
            return ("simple", payload.decode())
        if typ == "-":
            return ("error", payload.decode())
        if typ == ":":
            return ("int", int(payload))
        if typ == "$":
            n = int(payload)
            if n == -1:
                return ("bulk", None)
            data = self._read_n(n)
            self._read_n(2)  # CRLF
            return ("bulk", data.decode("utf-8", "replace"))
        if typ == "*":
            n = int(payload)
            if n == -1:
                return ("array", None)
            return ("array", [self.read() for _ in range(n)])
        raise ValueError(f"unknown RESP type {typ!r}")


def tcp_command(addr, cmd, timeout=10):
    host, port = addr.rsplit(":", 1)
    sock = socket.create_connection((host, int(port)), timeout=timeout)
    try:
        sock.sendall(resp_encode(cmd))
        return RESPReader(sock).read()
    finally:
        sock.close()


class TCPClient:
    def __init__(self, addr):
        host, port = addr.rsplit(":", 1)
        self.sock = socket.create_connection((host, int(port)), timeout=15)
        self.reader = RESPReader(self.sock)

    def send(self, cmd):
        self.sock.sendall(resp_encode(cmd))

    def read(self):
        return self.reader.read()

    def close(self):
        self.sock.close()


# ------------------------------- HTTP -----------------------------------

def http_request(base, method, path, body=None, raw_body=None, timeout=10):
    url = base + path
    data = None
    headers = {}
    if raw_body is not None:
        data = raw_body if isinstance(raw_body, bytes) else raw_body.encode()
        headers["Content-Type"] = "application/json"
    elif body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            text = resp.read().decode("utf-8", "replace")
            return resp.status, (json.loads(text) if text else {})
    except urllib.error.HTTPError as e:
        text = e.read().decode("utf-8", "replace")
        try:
            return e.code, json.loads(text)
        except json.JSONDecodeError:
            return e.code, {"raw": text}


def wait_http(base, deadline_s=15):
    end = time.time() + deadline_s
    last = None
    while time.time() < end:
        try:
            status, _ = http_request(base, "GET", "/health", timeout=2)
            if status == 200:
                return True
        except Exception as e:  # noqa: BLE001
            last = e
        time.sleep(0.2)
    print(f"  ! HTTP never became ready: {last}")
    return False


def free_port():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


# ----------------------------- process mgmt ------------------------------

class ServerProcess:
    def __init__(self, exe, workdir, resp_port, http_port):
        self.exe = os.path.abspath(exe)
        self.workdir = os.path.abspath(workdir)
        os.makedirs(self.workdir, exist_ok=True)
        self.resp_port = resp_port
        self.http_port = http_port
        self.resp_addr = f"127.0.0.1:{resp_port}"
        self.http_base = f"http://127.0.0.1:{http_port}"
        self.aof = os.path.join(self.workdir, "appendonly.aof")
        self.rdb = os.path.join(self.workdir, "dump.rdb")
        self.log_path = os.path.join(self.workdir, "server.log")
        self.proc = None
        self.log_f = None

    def start(self):
        self.log_f = open(self.log_path, "ab", buffering=0)
        args = [
            self.exe, "server",
            "--resp-port", str(self.resp_port),
            "--http-port", str(self.http_port),
            "--rdb-path", self.rdb,
            "--aof-path", self.aof,
            "--aof-fsync", "always",
        ]
        kwargs = {"stdout": self.log_f, "stderr": subprocess.STDOUT, "cwd": self.workdir}
        if sys.platform.startswith("win"):
            # New process group so CTRL_BREAK can be targeted at the server.
            kwargs["creationflags"] = subprocess.CREATE_NEW_PROCESS_GROUP
        else:
            kwargs["start_new_session"] = True
        self.proc = subprocess.Popen(args, **kwargs)
        if not wait_http(self.http_base):
            raise RuntimeError("server failed to start; see " + self.log_path)
        return self

    def stop_graceful(self, timeout=25):
        """Signal the server the way an operator would. Returns the stop method."""
        p = self.proc
        method = "signal"
        try:
            if sys.platform.startswith("win"):
                # CTRL_BREAK maps to the Go runtime's SIGINT path.
                p.send_signal(signal.CTRL_BREAK_EVENT)
            else:
                os.killpg(os.getpgid(p.pid), signal.SIGTERM)
        except Exception as e:  # noqa: BLE001
            print(f"  ! sending graceful signal failed: {e}")
            method = "terminate"
            try:
                p.terminate()
            except Exception:  # noqa: BLE001
                pass
        try:
            p.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            print("  ! server did not exit after graceful signal; terminating")
            method = "terminate-timeout"
            p.terminate()
            try:
                p.wait(timeout=10)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait()
        if self.log_f:
            self.log_f.flush()
        return method

    def log_tail(self, n=25):
        try:
            with open(self.log_path, "rb") as f:
                lines = f.read().decode("utf-8", "replace").splitlines()
            return "\n".join(lines[-n:])
        except OSError:
            return ""


# ------------------------------ checks ----------------------------------

class Checker:
    def __init__(self):
        self.failures = []
        self.passes = 0

    def check(self, name, cond, detail=""):
        if cond:
            self.passes += 1
            print(f"  PASS  {name}")
        else:
            self.failures.append((name, detail))
            print(f"  FAIL  {name}  {detail}")

    def expect(self, name, actual, expected):
        ok = actual == expected
        self.check(f"{name} (got={actual!r}, want={expected!r})", ok)
        return ok


def run_data_phase(srv, chk, expected_rw):
    addr = srv.resp_addr
    base = srv.http_base
    # Absolute deadlines recorded at write time on the same machine clock as
    # the server. Post-restart checks compare against these exact instants,
    # so verification stays valid even if the rewrite/restart phase is slow.
    deadlines = {}

    # 1. TTL keys through both entries.
    deadlines["e2e_tcp"] = int(time.time() * 1000) + 30_000
    r = tcp_command(addr, ["SET", "e2e_tcp", "tcp-val", "EX", "30"])
    chk.expect("TCP SET EX 30 -> OK", r, ("simple", "OK"))

    deadlines["e2e_http"] = int(time.time() * 1000) + 30_000
    status, body = http_request(base, "POST", "/v1/kv/e2e_http?ttl=30",
                                body={"value": "http-val"})
    chk.check("HTTP POST ttl=30 -> 200", status == 200, str(body))

    deadlines["e2e_http_raw"] = int(time.time() * 1000) + 30_000
    status, _ = http_request(base, "POST", "/v1/kv/e2e_http_raw?ttl=30",
                             raw_body=b'"raw-http-val"')
    chk.check("HTTP raw-string POST ttl=30 -> 200", status == 200)

    deadline_ms = int(time.time() * 1000) + 8000
    deadlines["e2e_abs"] = deadline_ms
    r = tcp_command(addr, ["SET", "e2e_abs", "abs-val", "PXAT", str(deadline_ms)])
    chk.expect("TCP SET PXAT -> OK", r, ("simple", "OK"))

    tcp_command(addr, ["SET", "e2e_fast", "f", "EX", "1"])
    status, _ = http_request(base, "POST", "/v1/kv/e2e_fast2?ttl=1",
                             body={"value": "fast"})
    chk.check("HTTP fast key write -> 200", status == 200)

    # Transactional TTL write (long enough to survive the rewrite/restart phase
    # before the post-restart TTL assertion runs).
    deadlines["e2e_tx"] = int(time.time() * 1000) + 60_000
    c = TCPClient(addr)
    c.send(["MULTI"])
    chk.expect("MULTI -> OK", c.read(), ("simple", "OK"))
    c.send(["SET", "e2e_tx", "tx-val", "EX", "60"])
    chk.expect("queued SET EX -> QUEUED", c.read(), ("simple", "QUEUED"))
    c.send(["EXEC"])
    ex = c.read()
    chk.check("EXEC returns one OK", ex[0] == "array" and len(ex[1]) == 1
              and ex[1][0] == ("simple", "OK"), str(ex))
    c.close()

    # Cross-entry visibility.
    pttl = tcp_command(addr, ["PTTL", "e2e_http"])
    chk.check("HTTP TTL visible over TCP PTTL > 25s",
              pttl[0] == "int" and 25000 < pttl[1] <= 30500, str(pttl))
    status, ttl = http_request(base, "GET", "/v1/kv/e2e_tcp/ttl")
    chk.check("TCP TTL visible over HTTP /ttl > 25s",
              status == 200 and ttl.get("ttl_ms", 0) > 25000, str(ttl))

    # Let the 1s keys expire.
    time.sleep(1.4)
    g = tcp_command(addr, ["GET", "e2e_fast"])
    chk.check("expired TCP key GET -> bulk nil/empty",
              g[0] == "bulk" and g[1] in (None, ""), str(g))
    status, _ = http_request(base, "GET", "/v1/kv/e2e_fast2")
    chk.check("expired HTTP key GET -> 404", status == 404, f"status={status}")

    # 2. Rewrite under concurrent writes.
    tcp_command(addr, ["BGREWRITEAOF"])

    def tcp_writer(g):
        try:
            c = TCPClient(addr)
        except OSError:
            return
        try:
            for i in range(80):
                key = f"rw_tcp_{g}_{i}"
                val = f"tv_{g}_{i}"
                c.send(["SET", key, val])
                r = c.read()
                if r != ("simple", "OK"):
                    return
                expected_rw[key] = val
        finally:
            c.close()

    def http_writer(g):
        for i in range(60):
            key = f"rw_http_{g}_{i}"
            val = f"hv_{g}_{i}"
            try:
                status, _ = http_request(base, "POST", f"/v1/kv/{key}",
                                          body={"value": val}, timeout=5)
            except Exception:  # noqa: BLE001
                return
            if status != 200:
                return
            expected_rw[key] = val

    threads = []
    for g in range(4):
        t = threading.Thread(target=tcp_writer, args=(g,))
        t.start()
        threads.append(t)
    for g in range(2):
        t = threading.Thread(target=http_writer, args=(g,))
        t.start()
        threads.append(t)
    for t in threads:
        t.join()

    # Give the background rewrite (and its final fsync/swap) time to settle.
    time.sleep(2.0)
    return deadlines


def check_deadline(chk, addr, key, deadline_ms, tol_ms=2500):
    """Verify a key's post-restart PTTL matches the recorded absolute deadline.

    If the deadline has already passed by verification time, the correct
    behaviour is the key being gone (PTTL -2) and not resurrected.
    """
    r = tcp_command(addr, ["PTTL", key])
    expected_remaining = deadline_ms - int(time.time() * 1000)
    if expected_remaining <= 0:
        chk.check(f"after restart: {key} reached its deadline and stays absent",
                  r == ("int", -2), str(r))
        return
    got = r[1] if r[0] == "int" else r
    ok = r[0] == "int" and got > 0 and abs(got - expected_remaining) <= tol_ms
    chk.check(f"after restart: {key} absolute deadline preserved "
              f"(expected ~{expected_remaining}ms remaining, got {got})", ok, str(r))


def run_restart_verification(srv, chk, expected_rw, deadlines):
    addr = srv.resp_addr
    base = srv.http_base

    g = tcp_command(addr, ["GET", "e2e_tcp"])
    chk.expect("after restart: e2e_tcp value", g, ("bulk", "tcp-val"))
    check_deadline(chk, addr, "e2e_tcp", deadlines["e2e_tcp"])

    status, body = http_request(base, "GET", "/v1/kv/e2e_http")
    chk.check("after restart: HTTP key value", status == 200 and body.get("value") == "http-val",
              f"{status} {body}")
    status, ttl = http_request(base, "GET", "/v1/kv/e2e_http/ttl")
    got_deadline = ttl.get("expires_at_unix_ms")
    ok_http_ttl = (status == 200 and isinstance(got_deadline, (int, float))
                   and abs(int(got_deadline) - deadlines["e2e_http"]) <= 2500)
    chk.check("after restart: HTTP /ttl reports the preserved absolute deadline",
              ok_http_ttl, str(ttl))
    check_deadline(chk, addr, "e2e_http", deadlines["e2e_http"])

    status, body = http_request(base, "GET", "/v1/kv/e2e_http_raw")
    chk.check("after restart: raw HTTP string key", status == 200 and body.get("value") == "raw-http-val",
              f"{status} {body}")
    check_deadline(chk, addr, "e2e_http_raw", deadlines["e2e_http_raw"])

    check_deadline(chk, addr, "e2e_abs", deadlines["e2e_abs"], tol_ms=2000)

    g = tcp_command(addr, ["GET", "e2e_fast"])
    chk.check("after restart: expired TCP key did not resurrect",
              g[0] == "bulk" and g[1] in (None, ""), str(g))
    ttl = tcp_command(addr, ["TTL", "e2e_fast"])
    chk.expect("after restart: TTL e2e_fast -> -2", ttl, ("int", -2))
    status, _ = http_request(base, "GET", "/v1/kv/e2e_fast2")
    chk.check("after restart: expired HTTP key still 404", status == 404, f"status={status}")

    g = tcp_command(addr, ["GET", "e2e_tx"])
    chk.expect("after restart: transactional TTL key value", g, ("bulk", "tx-val"))
    check_deadline(chk, addr, "e2e_tx", deadlines["e2e_tx"])

    missing = 0
    for key, val in expected_rw.items():
        r = tcp_command(addr, ["GET", key], timeout=5)
        if r != ("bulk", val):
            missing += 1
            if missing <= 5:
                print(f"    missing/mismatch {key}: {r!r} want {val!r}")
    chk.check(f"after restart: all {len(expected_rw)} rewrite-window keys present",
              missing == 0, f"{missing} missing")


def run_shutdown_probe(srv, chk):
    """Third stop: refuse new conns while an in-flight DEBUG SLEEP is served."""
    addr = srv.resp_addr
    slow = socket.create_connection(addr.rsplit(":", 1), timeout=15)
    try:
        slow.sendall(resp_encode(["DEBUG", "SLEEP", "1.5"]))
        time.sleep(0.3)

        # Trigger the graceful stop in a background thread (stop waits up to 25s).
        stop_result = {}
        def do_stop():
            stop_result["method"] = srv.stop_graceful(timeout=20)
        t = threading.Thread(target=do_stop)
        t.start()

        # Wait for listener closure: probes then must be refused.
        refused = False
        end = time.time() + 3
        while time.time() < end:
            try:
                c = socket.create_connection(addr.rsplit(":", 1), timeout=0.2)
                c.close()
                time.sleep(0.02)
            except OSError:
                refused = True
                break
        chk.check("shutdown probe: new TCP connections refused", refused)

        burst_refused = 0
        for _ in range(5):
            try:
                c = socket.create_connection(addr.rsplit(":", 1), timeout=0.2)
                c.close()
            except OSError:
                burst_refused += 1
        chk.check("shutdown probe: burst of new dials all refused (5/5)",
                  burst_refused == 5, f"refused={burst_refused}/5")

        slow.settimeout(6)
        reader = RESPReader(slow)
        reply = reader.read()
        chk.expect("shutdown probe: in-flight DEBUG SLEEP replied", reply, ("simple", "OK"))
        t.join(timeout=25)
        chk.check("shutdown probe: server exited via graceful signal",
                  stop_result.get("method") == "signal", f"method={stop_result.get('method')}")
        log = srv.log_tail()
        chk.check("shutdown probe: log shows graceful shutdown sequence",
                  "shutting down gracefully" in log and "shutdown complete" in log,
                  log[-400:])
    finally:
        try:
            slow.close()
        except OSError:
            pass


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--exe", default=os.path.join("verify", "run", "kache-e2e.exe"))
    ap.add_argument("--workdir", default=os.path.join("verify", "run", "data"))
    ap.add_argument("--no-shutdown-probe", action="store_true")
    args = ap.parse_args()

    if not os.path.exists(args.exe):
        print(f"binary not found: {args.exe}\nBuild it first, e.g. "
              f"`bash verify/run_e2e.sh` or `go build -o {args.exe} .`")
        return 2

    chk = Checker()
    expected_rw = {}

    rp, hp = free_port(), free_port()
    print(f"[1/4] starting server (resp={rp}, http={hp})")
    srv = ServerProcess(args.exe, args.workdir, rp, hp)
    srv.start()
    try:
        print("[2/4] writing TTL keys + concurrent rewrite")
        deadlines = run_data_phase(srv, chk, expected_rw)

        print("[3/4] graceful stop + restart and verification")
        method = srv.stop_graceful()
        print(f"  stop method: {method}")
        log = srv.log_tail()
        chk.check("first stop used graceful signal path", method == "signal",
                  f"method={method}; log tail:\n{log[-600:]}")
        chk.check("first stop logged graceful sequence",
                  "shutting down gracefully" in log and "shutdown complete" in log,
                  log[-600:])

        # Reuse the same ports and data directory (simulates process restart).
        srv2 = ServerProcess(args.exe, args.workdir, rp, hp)
        srv2.log_path = srv.log_path  # append to the same log
        srv2.start()
        try:
            run_restart_verification(srv2, chk, expected_rw, deadlines)

            print("[4/4] shutdown drain/refusal probe")
            if args.no_shutdown_probe:
                m = srv2.stop_graceful()
                print(f"  final stop method: {m}")
            else:
                run_shutdown_probe(srv2, chk)
        finally:
            if srv2.proc and srv2.proc.poll() is None:
                srv2.proc.terminate()
                try:
                    srv2.proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    srv2.proc.kill()
    finally:
        if srv.proc and srv.proc.poll() is None:
            srv.proc.terminate()

    print(f"\n==== {chk.passes} checks passed, {len(chk.failures)} failed ====")
    for name, detail in chk.failures:
        print(f"  FAILED: {name} -- {detail}")
    return 1 if chk.failures else 0


if __name__ == "__main__":
    sys.exit(main())
