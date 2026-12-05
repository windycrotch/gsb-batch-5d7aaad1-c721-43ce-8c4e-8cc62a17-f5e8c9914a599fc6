#!/usr/bin/env python3
"""Self-contained Redfish stub for magellan's power-idempotency acceptance test.

It models one ComputerSystem (Node0) whose PowerState reacts to
#ComputerSystem.Reset POSTs, and counts the Reset actions it actually receives.
The count is the ground truth for "the BMC was told exactly once".

Endpoints:
  GET  /redfish/v1/                                        service root
  GET  /redfish/v1/Systems                                 one-element collection
  GET  /redfish/v1/Systems/Node0                           stateful ComputerSystem
  POST /redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset
  GET  /reset-count                                         test introspection
  POST /control/block-reset, /control/unblock-reset        gate Reset handling
  GET  /control/state                                       block state

Usage: redfish_stub.py --port <port> [--freeze-state]
With --freeze-state, Reset never changes PowerState (used to force wait
timeouts). Authentication accepts any basic-auth credentials.
"""

import argparse
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SERVICE_ROOT = {
    "@odata.id": "/redfish/v1/",
    "@odata.type": "#ServiceRoot.v1_2_0.ServiceRoot",
    "Id": "RootService",
    "Name": "Root Service",
    "RedfishVersion": "1.2.0",
    "Systems": {"@odata.id": "/redfish/v1/Systems"},
    "Managers": {"@odata.id": "/redfish/v1/Managers"},
}

ALLOWED_RESET_TYPES = [
    "On", "ForceOn", "ForceOff", "GracefulShutdown",
    "ForceRestart", "GracefulRestart", "PowerCycle",
]

ON_RESET = {"On", "ForceOn"}
OFF_RESET = {"ForceOff", "GracefulShutdown"}


class StubState:
    def __init__(self, freeze_state: bool):
        self.lock = threading.Lock()
        self.state = "Off"
        self.reset_count = 0
        self.enter_count = 0
        self.reset_bodies = []
        self.freeze_state = freeze_state
        # blocking==True means Reset handlers must park on release_gate.
        self.blocking = False
        # release_gate is set while blocking is armed; handlers wait on it, and
        # unblocking clears it so wait() blocks until the next clear... see
        # the control endpoints for the explicit state transitions.
        self.release_gate = threading.Event()
        # entered is fired once a Reset handler has reached the (blocked) gate.
        self.entered = threading.Event()


STATE = StubState(freeze_state=False)


def system_payload():
    return {
        "@odata.id": "/redfish/v1/Systems/Node0",
        "@odata.type": "#ComputerSystem.v1_5_0.ComputerSystem",
        "Id": "Node0",
        "Name": "Node0",
        "PowerState": STATE.state,
        "Actions": {
            "#ComputerSystem.Reset": {
                "target": "/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset",
                "ResetType@Redfish.AllowableValues": ALLOWED_RESET_TYPES,
            }
        },
    }


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):  # quiet; the test driver prints verdicts
        return

    def _send(self, code, payload=None):
        body = b"" if payload is None else json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if body:
            self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/redfish/v1/" or path == "/redfish/v1":
            self._send(200, SERVICE_ROOT)
        elif path == "/redfish/v1/Systems":
            self._send(200, {"Members": [{"@odata.id": "/redfish/v1/Systems/Node0"}]})
        elif path == "/redfish/v1/Systems/Node0":
            with STATE.lock:
                self._send(200, system_payload())
        elif path == "/reset-count":
            with STATE.lock:
                self._send(200, {"resetCount": STATE.reset_count,
                                 "enterCount": STATE.enter_count,
                                 "resetBodies": list(STATE.reset_bodies),
                                 "powerState": STATE.state})
        elif path == "/control/state":
            with STATE.lock:
                self._send(200, {"blocking": STATE.blocking,
                                 "entered": STATE.entered.is_set()})
        else:
            # Minimal stand-ins for manager/session crawls magellan performs.
            self._send(200, {"Members": [], "Members@odata.count": 0})

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        length = int(self.headers.get("Content-Length", "0") or 0)
        raw = self.rfile.read(length) if length else b""
        try:
            payload = json.loads(raw.decode()) if raw else {}
        except json.JSONDecodeError:
            payload = {}

        if path == "/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset":
            # Record entry before the gate so a blocked leader is observable.
            with STATE.lock:
                STATE.enter_count += 1
                should_block = STATE.blocking
            if should_block:
                STATE.entered.set()
                # Park while blocking remains armed. release_gate stays
                # cleared during a block; unblock sets it to release waiters.
                STATE.release_gate.wait()
            reset_type = payload.get("ResetType", "")
            with STATE.lock:
                STATE.reset_count += 1
                STATE.reset_bodies.append(reset_type)
                if not STATE.freeze_state:
                    if reset_type in ON_RESET:
                        STATE.state = "On"
                    elif reset_type in OFF_RESET:
                        STATE.state = "Off"
            self.send_response(204)
            self.end_headers()
            return

        if path == "/control/block-reset":
            with STATE.lock:
                STATE.entered.clear()
                STATE.release_gate.clear()
                STATE.blocking = True
            self._send(200, {"blocking": True})
            return
        if path == "/control/unblock-reset":
            with STATE.lock:
                STATE.blocking = False
                STATE.release_gate.set()
            self._send(200, {"blocking": False})
            return

        self._send(404, {"error": "unknown path: " + path})


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--freeze-state", action="store_true")
    args = parser.parse_args()
    STATE.freeze_state = args.freeze_state
    server = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    print(f"redfish stub listening on 127.0.0.1:{args.port} freeze={args.freeze_state}",
          flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
