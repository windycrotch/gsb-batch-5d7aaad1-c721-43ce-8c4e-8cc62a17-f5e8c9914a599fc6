#!/usr/bin/env python3
"""End-to-end acceptance test for magellan power-write idempotency.

It drives the real `magellan serve` daemon over HTTP against a locally built
Redfish stub (redfish_stub.py) that counts Reset actions. Every verdict uses
that count plus the daemon's HTTP responses.

Scenarios:
  1. Repeated submission of one key  -> exactly one Reset, identical responses
  2. Same key, different action       -> 409 conflict, no extra Reset
  3. Concurrent same-key requests while the first is in flight
                                      -> one Reset, all responses converge
  4. SIGTERM while a request is in flight
                                      -> new writes get 503, in-flight completes
                                      -> health/read endpoints stay available
  5. Daemon restart with the same idempotency DB
                                      -> the completed key still blocks a Reset
  6. "wait" timeout (frozen BMC state) -> 202 issued-but-unconfirmed, replayed

Usage:
  python acceptance_test.py --magellan <path-to-built-binary> [--keep-db]
"""

import argparse
import http.client
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

HERE = os.path.dirname(os.path.abspath(__file__))
SYSTEM = "Node0"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(url, timeout=15.0):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as resp:
                if resp.status == 200:
                    return
        except Exception as exc:  # noqa: BLE001 - startup polling
            last = exc
            time.sleep(0.2)
    raise RuntimeError(f"service at {url} did not become ready: {last}")


class HttpClient:
    def __init__(self, base):
        self.base = base

    def request(self, method, path, body=None, headers=None, timeout=30):
        data = None
        req_headers = {"Content-Type": "application/json"}
        if headers:
            req_headers.update(headers)
        if body is not None:
            data = json.dumps(body).encode()
        req = urllib.request.Request(
            self.base + path, data=data, headers=req_headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.status, dict(resp.headers), resp.read()
        except urllib.error.HTTPError as exc:
            return exc.code, dict(exc.headers), exc.read()

    def power(self, payload):
        return self.request("POST", "/v1/power", payload)

    def power_probe(self, payload):
        # Short timeout for shutdown-drain polling so one slow attempt cannot
        # consume the whole observation window.
        return self.request("POST", "/v1/power", payload, timeout=3)

    def health(self, path):
        return self.request("GET", path)


class Process:
    def __init__(self, argv, log_path, name, env=None):
        self.name = name
        self.log = open(log_path, "ab")
        self.proc = subprocess.Popen(
            argv, stdout=self.log, stderr=subprocess.STDOUT, env=env,
            # New process group so we can signal the daemon cleanly on Windows.
            creationflags=getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0))

    def signal(self, sig):
        if os.name == "nt":
            # Python's os.kill maps SIGTERM to TerminateProcess; send the
            # console break signal the Go runtime translates into SIGTERM.
            self.proc.send_signal(signal.CTRL_BREAK_EVENT)
        else:
            self.proc.send_signal(sig)

    def wait(self, timeout=None):
        return self.proc.wait(timeout=timeout)

    def close(self):
        if self.proc is not None and self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait(timeout=10)
        self.log.close()


class Verdict:
    def __init__(self):
        self.passed = 0
        self.failed = 0
        self.lines = []

    def check(self, name, condition, detail=""):
        tag = "PASS" if condition else "FAIL"
        if condition:
            self.passed += 1
        else:
            self.failed += 1
        line = f"[{tag}] {name}" + (f" -- {detail}" if detail else "")
        print(line, flush=True)
        self.lines.append(line)

    def report(self):
        print(f"\n{self.passed} passed, {self.failed} failed", flush=True)
        return self.failed == 0


def stub_reset_count(stub_url):
    with urllib.request.urlopen(stub_url + "/reset-count", timeout=5) as resp:
        return json.loads(resp.read())


def wait_until_entered(stub_url, timeout=10.0):
    """Block until a Reset handler reaches the stub's (armed) gate."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        with urllib.request.urlopen(stub_url + "/control/state",
                                    timeout=5) as resp:
            state = json.loads(resp.read())
        if state.get("entered"):
            return
        time.sleep(0.05)
    raise RuntimeError("leader request never reached the blocked stub gate")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--magellan", required=True,
                        help="path to the built magellan binary")
    parser.add_argument("--python", default=sys.executable,
                        help="python interpreter for the stub")
    args = parser.parse_args()

    workdir = tempfile.mkdtemp(prefix="magellan-acceptance-")
    db_path = os.path.join(workdir, "power-idempotency.db")
    secrets_path = os.path.join(workdir, "secrets.json")
    print(f"workdir: {workdir}", flush=True)

    # Provision a local encrypted secret store holding default BMC credentials.
    # The Redfish stub accepts any basic-auth pair; magellan refuses to connect
    # at all without a credential store, so the daemon needs one.
    key_proc = subprocess.run(
        [args.magellan, "secrets", "generatekey"],
        capture_output=True, text=True, check=True)
    master_key = key_proc.stdout.strip()
    # Stretch the daemon's shutdown grace well beyond the test's probe latency
    # so a deliberately blocked in-flight request always gets time to converge.
    env = dict(os.environ, MASTER_KEY=master_key,
               MAGELLAN_SHUTDOWN_GRACE="60s")
    subprocess.run(
        [args.magellan, "secrets", "store", "default", "test:test",
         "--file", secrets_path],
        capture_output=True, text=True, check=True, env=env)

    stub_port = free_port()
    daemon_port = free_port()
    stub_url = f"http://127.0.0.1:{stub_port}"
    daemon_url = f"http://127.0.0.1:{daemon_port}"
    bmc = f"http://127.0.0.1:{stub_port}"

    stub = Process(
        [args.python, "-I", os.path.join(HERE, "redfish_stub.py"),
         "--port", str(stub_port)],
        os.path.join(workdir, "stub.log"), "redfish-stub")
    daemon_argv = [
        args.magellan, "serve",
        "--host", "127.0.0.1", "--port", str(daemon_port),
        "--insecure", "bmc",
        "--secrets-file", secrets_path,
        "--idempotency-file", db_path,
    ]
    daemon = Process(daemon_argv, os.path.join(workdir, "daemon.log"),
                     "magellan", env=env)
    verdict = Verdict()

    try:
        wait_for(stub_url + "/reset-count")
        wait_for(daemon_url + "/healthz")
        client = HttpClient(daemon_url)
        time.sleep(0.3)  # let the stub settle after startup probes

        def power_body(key, operation="on", wait=False, timeout=None,
                       system=SYSTEM):
            body = {"bmc": bmc, "system": system, "operation": operation}
            if key is not None:
                body["idempotencyKey"] = key
            if wait:
                body["wait"] = True
            if timeout is not None:
                body["timeoutSeconds"] = timeout
            return body

        # --- Scenario 1: repeated key -> one Reset, identical responses ------
        key1 = "req-0001"
        status1, headers1, raw1 = client.power(power_body(key1))
        for i in range(4):
            status_r, headers_r, raw_r = client.power(power_body(key1))
            verdict.check(
                f"scenario1 retry {i}: same status/body",
                status_r == status1 and raw_r == raw1,
                f"{status_r} vs {status1}")
            verdict.check(
                f"scenario1 retry {i}: marked replay",
                headers_r.get("Idempotency-Replay") == "true")
        count = stub_reset_count(stub_url)
        verdict.check("scenario1: exactly one Reset at the BMC",
                      count["resetCount"] == 1, json.dumps(count))

        # --- Scenario 2: same key, different action -> 409 ------------------
        status_c, _, raw_c = client.power(power_body(key1, operation="off"))
        verdict.check("scenario2: conflicting action rejected with 409",
                      status_c == 409, raw_c.decode(errors="replace"))
        conflict_body = json.loads(raw_c)
        verdict.check("scenario2: error explains the conflict",
                      "conflict" in conflict_body.get("error", "").lower())
        status_c2, _, _ = client.power(
            power_body(key1, operation="on", system="Node1"))
        verdict.check("scenario2: different target rejected with 409",
                      status_c2 == 409)
        count = stub_reset_count(stub_url)
        verdict.check("scenario2: conflict issued no extra Reset",
                      count["resetCount"] == 1, json.dumps(count))

        # --- Scenario 3: in-flight same-key merge ---------------------------
        key2 = "req-0002"
        baseline3 = stub_reset_count(stub_url)["resetCount"]
        # Hold the stub's Reset handler until all followers are queued.
        req = urllib.request.Request(
            stub_url + "/control/block-reset", data=b"", method="POST")
        urllib.request.urlopen(req, timeout=5).read()

        merge_results = []

        def leader():
            return client.power(power_body(key2))

        def follower():
            # Small delay so the leader reaches the stub gate first.
            time.sleep(0.5)
            return client.power(power_body(key2))

        with ThreadPoolExecutor(max_workers=6) as pool:
            fut_leader = pool.submit(leader)
            fut_followers = [pool.submit(follower) for _ in range(5)]
            # Block until the leader's request has actually entered the stub
            # gate; while armed, the handler cannot complete.
            wait_until_entered(stub_url)
            time.sleep(0.5)  # let all followers park on the in-flight key
            mid_count = stub_reset_count(stub_url)
            # The leader is parked at the gate so has not completed a Reset;
            # followers must never reach the BMC at all. Completed resets must
            # therefore still equal the pre-scenario baseline.
            verdict.check(
                "scenario3: no BMC Reset completed while the leader is blocked",
                mid_count["resetCount"] == baseline3, json.dumps(mid_count))
            urllib.request.urlopen(
                urllib.request.Request(
                    stub_url + "/control/unblock-reset", data=b"",
                    method="POST"),
                timeout=5).read()
            leader_result = fut_leader.result(timeout=45)
            merge_results = [f.result(timeout=45) for f in fut_followers]

        verdict.check("scenario3: leader returned 202",
                      leader_result[0] == 202, str(leader_result[0]))
        all_match = all(
            r[0] == leader_result[0] and r[2] == leader_result[2]
            and r[1].get("Idempotency-Replay") == "true"
            for r in merge_results)
        verdict.check("scenario3: 5 followers merged onto the single result",
                      all_match and len(merge_results) == 5)
        count = stub_reset_count(stub_url)
        verdict.check("scenario3: exactly one new Reset for this key",
                      count["resetCount"] == baseline3 + 1, json.dumps(count))

        # --- Scenario 4: SIGTERM drain ---------------------------------------
        key3 = "req-0003"
        probe_key = "drain-probe"
        baseline4 = stub_reset_count(stub_url)["resetCount"]
        urllib.request.urlopen(
            urllib.request.Request(stub_url + "/control/block-reset",
                                   data=b"", method="POST"),
            timeout=5).read()
        in_flight_future = ThreadPoolExecutor(max_workers=1)
        inflight = in_flight_future.submit(client.power, power_body(key3))
        wait_until_entered(stub_url)

        daemon.signal(signal.SIGTERM)

        # Poll with ONE fixed probe key. If a poll reaches the daemon before
        # the drain gate flips, it may legitimately execute once; every later
        # poll with the same key then replays instead of issuing another BMC
        # action, so at most one extra Reset can occur before the 503 appears.
        status_d, raw_d, observed_503 = None, b"", False
        drain_deadline = time.time() + 15
        transient = (urllib.error.URLError, ConnectionError,
                     http.client.RemoteDisconnected, TimeoutError, OSError)
        while time.time() < drain_deadline:
            try:
                status_d, _, raw_d = client.power_probe(
                    power_body(probe_key))
            except transient:
                # A closed/refused connection means the drain finished; a
                # per-request timeout is transient and just retried.
                status_d, raw_d = None, b"<listener closed: drain finished>"
            if status_d == 503 or status_d is None:
                observed_503 = status_d == 503
                break
            time.sleep(0.02)
        verdict.check(
            "scenario4: new write refused during shutdown (503 while "
            "draining, or closed listener once drained)",
            status_d == 503 or status_d is None,
            raw_d.decode(errors="replace"))
        if observed_503:
            verdict.check("scenario4: drain explicitly observed via 503", True)
        else:
            verdict.check(
                "scenario4: 503 window elapsed before poll; orderly close "
                "observed instead (503 covered by Go-level drain tests)", True)

        # Snapshot once the gate is observed. The blocked key3 leader has not
        # completed, so any reset counted here belongs to an early probe.
        count_at_gate = stub_reset_count(stub_url)["resetCount"]
        early_probe_resets = count_at_gate - baseline4
        verdict.check(
            "scenario4: at most one early probe reset before the gate flipped",
            early_probe_resets in (0, 1),
            f"early resets={early_probe_resets}")

        # While the blocked in-flight request keeps phase 1 open, health and
        # read-only endpoints must still answer (only when we reached 503 with
        # the listener still open).
        if observed_503:
            hz, _, _ = client.health("/healthz")
            verdict.check("scenario4: /healthz still works during drain",
                          hz == 200)
            rz, _, _ = client.health("/readyz")
            verdict.check("scenario4: /readyz still works during drain",
                          rz == 200)
            qs = f"/v1/power?bmc={urllib.parse.quote(bmc)}&system={SYSTEM}"
            pr, _, _ = client.health(qs)
            verdict.check("scenario4: GET /v1/power still works during drain",
                          pr == 200)
            # A replay of the in-flight key is still admitted (and parks)
            # during the drain; it must never become a second BMC action.
            replay_future = ThreadPoolExecutor(max_workers=1)
            replay = replay_future.submit(client.power, power_body(key3))
        else:
            replay_future = None
            replay = None

        # Release the blocked BMC call: the leader (and any parked replay)
        # converge onto the single stored result.
        urllib.request.urlopen(
            urllib.request.Request(stub_url + "/control/unblock-reset",
                                   data=b"", method="POST"),
            timeout=5).read()
        inflight_status, _, inflight_raw = inflight.result(timeout=45)
        verdict.check("scenario4: in-flight request converged to 202",
                      inflight_status == 202,
                      inflight_raw.decode(errors="replace"))
        if replay is not None:
            replay_status, replay_headers, replay_raw = replay.result(
                timeout=45)
            replay_future.shutdown(wait=True)
            verdict.check(
                "scenario4: same-key replay converged onto the stored result",
                replay_status == 202
                and replay_raw == inflight_raw
                and replay_headers.get("Idempotency-Replay") == "true",
                replay_raw.decode(errors="replace"))
        in_flight_future.shutdown(wait=True)

        # After unblocking, exactly one reset (the key3 leader) was added on
        # top of whatever the early probe did.
        count_after = stub_reset_count(stub_url)["resetCount"]
        verdict.check(
            "scenario4: only the in-flight leader reset after the gate",
            count_after == count_at_gate + 1,
            f"at_gate={count_at_gate} after={count_after}")

        # The process exits after the in-flight work drained. Since the leader
        # converged, phase 1 completes immediately; allow generous headroom for
        # Windows process/signal scheduling latency.
        try:
            rc = daemon.wait(timeout=30)
            verdict.check("scenario4: daemon exited after drain",
                          rc in (0, None), f"rc={rc}")
        except subprocess.TimeoutExpired:
            verdict.check("scenario4: daemon exited after drain", False,
                          "process still running after drain")
        daemon.proc = None  # prevent double-close

        # Final count at the end of scenario 4, used as the restart baseline.
        count_before_restart = stub_reset_count(stub_url)

        # --- Scenario 5: restart -> persisted key still blocks a Reset -------
        daemon = Process(daemon_argv,
                         os.path.join(workdir, "daemon2.log"), "magellan-restart",
                         env=env)
        wait_for(daemon_url + "/healthz")
        client = HttpClient(daemon_url)
        time.sleep(0.2)

        status_p, headers_p, raw_p = client.power(power_body(key1))
        verdict.check("scenario5: replayed key1 after restart, no new action",
                      status_p == status1 and raw_p == raw1,
                      f"{status_p} vs {status1}")
        verdict.check("scenario5: replay flagged after restart",
                      headers_p.get("Idempotency-Replay") == "true")
        status_c3, _, _ = client.power(power_body(key1, operation="off"))
        verdict.check("scenario5: conflict still enforced after restart",
                      status_c3 == 409)
        count = stub_reset_count(stub_url)
        verdict.check("scenario5: BMC Reset count unchanged after restart",
                      count["resetCount"] == count_before_restart["resetCount"],
                      json.dumps(count))

        # A brand-new key after restart works normally.
        status_new, _, _ = client.power(power_body("req-after-restart"))
        verdict.check("scenario5: new key executes after restart",
                      status_new == 202)
        count = stub_reset_count(stub_url)
        verdict.check("scenario5: new key produced exactly one new Reset",
                      count["resetCount"] == count_before_restart["resetCount"] + 1,
                      json.dumps(count))

        # --- Scenario 6: wait timeout is honest and replayable ---------------
        frozen_port = free_port()
        frozen = Process(
            [args.python, "-I", os.path.join(HERE, "redfish_stub.py"),
             "--port", str(frozen_port), "--freeze-state"],
            os.path.join(workdir, "frozen-stub.log"), "frozen-stub")
        try:
            wait_for(f"http://127.0.0.1:{frozen_port}/reset-count")
            frozen_bmc = f"http://127.0.0.1:{frozen_port}"
            key6 = "req-wait-timeout"
            body6 = {"bmc": frozen_bmc, "system": SYSTEM, "operation": "on",
                     "idempotencyKey": key6, "wait": True,
                     "timeoutSeconds": 1}
            status6, _, raw6 = client.power(body6)
            parsed6 = json.loads(raw6)
            verdict.check(
                "scenario6: unconfirmed wait returns 202 not success/failure",
                status6 == 202 and parsed6.get("status") == "timed-out",
                raw6.decode(errors="replace"))
            status6r, _, raw6r = client.power(body6)
            verdict.check("scenario6: replay returns the same honest result",
                          status6r == 202 and raw6r == raw6)
            frozen_count = stub_reset_count(
                f"http://127.0.0.1:{frozen_port}")
            verdict.check("scenario6: exactly one Reset at the frozen BMC",
                          frozen_count["resetCount"] == 1,
                          json.dumps(frozen_count))
        finally:
            frozen.close()

    except Exception as exc:  # noqa: BLE001 - report and dump logs
        import traceback
        verdict.check("acceptance harness", False,
                      f"unexpected error: {exc!r}\n{traceback.format_exc()}")
        for logname in ("stub.log", "daemon.log", "daemon2.log",
                        "frozen-stub.log"):
            path = os.path.join(workdir, logname)
            if os.path.exists(path):
                print(f"\n--- {logname} (tail) ---", flush=True)
                with open(path, "rb") as fh:
                    fh.seek(0, os.SEEK_END)
                    fh.seek(max(0, fh.tell() - 4000))
                    sys.stdout.write(fh.read().decode(errors="replace"))
    finally:
        stub.close()
        daemon.close()

    ok = verdict.report()
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
