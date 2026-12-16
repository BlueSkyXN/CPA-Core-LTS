"""Run against Q/core and Q/release/cpa-provider-copilot.{dylib,so} with a disposable CLI home."""

import collections
import http.client
import http.server
import json
import os
import pathlib
import re
import secrets
import socket
import subprocess
import sys
import tempfile
import threading
import time

P = pathlib.Path
Q = P(os.environ["Q"]).resolve()
H = "127.0.0.1"
mode = os.getenv("AUDIT_MODE", "default")

models = {"gpt-4.1": "/chat/completions", "claude-opus-5.5": "/v1/messages", "gpt-5.3-codex": "/responses"}
all_models = list(models) + ["copilot/fusion-" + m for m in ("standard", "high", "max")]
records = []
trans = []
seen = []
large = False
call_tool = False
wire = []


class Mock(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def send(self, ob, code=200, token=None, sse=False):
        data = json.dumps(ob).encode()
        if sse:
            data = b"data: " + data + b"\n\ndata: [DONE]\n\n"
        self.send_response(code)
        if token:
            self.send_header("Copilot-Session-Token", token)
        self.send_header("Content-Type", "text/event-stream" if sse else "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self.do_POST()

    def do_POST(self):
        path = self.path.split("?")[0]
        req = self.rfile.read(int(self.headers.get("Content-Length") or "0"))
        try:
            payload = json.loads(req or b"{}")
        except Exception:
            payload = {}
        global large, call_tool
        seen.append(path)
        if path == "/copilot_internal/v2/token":
            return self.send(
                dict(token=secrets.token_hex(16), refresh_in=1800, expires_at=int(time.time()) + 3500)
            )
        if path == "/copilot_internal/user":
            return self.send(dict(copilot_plan="individual"))
        if path == "/models":
            return self.send(
                dict(
                    data=[
                        dict(
                            id=m,
                            policy=dict(state="enabled"),
                            supported_endpoints=[ep],
                            capabilities=dict(type="chat"),
                        )
                        for m, ep in models.items()
                    ]
                )
            )
        if path == "/meta":
            return self.send(
                dict(
                    auto=dict(
                        tiers=[
                            dict(id=k, enabled=True) for k in ("balance", "hydrafusion", "hydrafusion-max")
                        ]
                    )
                )
            )
        if path == "/user":
            return self.send(dict(login="local-fixture"))
        if path not in ["/auto", "/model/fusion", *models.values()]:
            return self.send({}, 404)
        prompt = (
            "codex"
            if b"CONTEXT CHECKPOINT COMPACTION" in req
            else "legacy"
            if b"Please provide a concise and comprehensive summary" in req
            else "custom"
            if b"probe-custom-72" in req
            else "other"
        )
        trans.append(
            dict(
                default=b"Another language model started to solve",
                legacy=b"Context summary from previous turns:",
                custom=b"probe-prefix-72",
            )[mode]
            in req
            and b"probe-success" in req
        )
        wire.append(req)
        records.append((path, prompt, payload.get("stream", False), payload.get("model", "")))
        expires = int(time.time()) + 3600
        grant = secrets.token_hex(10)
        if path == "/auto":
            return self.send(
                dict(
                    selected_model=dict(
                        id="gpt-4.1",
                        supported_endpoints=["/chat/completions"],
                        model_picker_enabled=False,
                        capabilities=dict(type="chat", supports=dict(tool_calls=True, vision=True)),
                    ),
                    session_token=grant,
                    expires_at=expires,
                )
            )
        if path == "/model/fusion":
            return self.send(
                dict(
                    plan_version="2",
                    session=dict(token=grant, expires_at=expires),
                    fusion_pattern="solo",
                    fusion_mode=payload.get("fusion_mode"),
                    steps=[dict(role="generation", model_id="gpt-4.1", reasoning_effort="high")],
                ),
                token=grant,
            )
        model = payload.get("model")
        if path == "/v1/messages":
            return self.send(
                dict(
                    id="msg_1",
                    type="message",
                    role="assistant",
                    model=model,
                    content=[dict(type="text", text="probe-success")],
                    stop_reason="end_turn",
                    usage=dict(input_tokens=3, output_tokens=2),
                )
            )
        if path == "/responses":
            return self.send(
                dict(
                    object="response",
                    id="resp_local" + str(len(records)),
                    model=model,
                    status="completed",
                    output=[
                        dict(
                            type="message",
                            id="msg_local",
                            role="assistant",
                            content=[dict(type="output_text", text="probe-success")],
                        )
                    ],
                    usage=dict(input_tokens=3, output_tokens=2, total_tokens=5),
                )
            )
        stream = payload.get("stream", False)
        if stream and call_tool:
            call_tool = False
            fn = dict(
                name="fixture_lookup",
                arguments=json.dumps(dict(plan=[dict(step="fixture-step", status="completed")])),
            )
            return self.send(
                dict(
                    id="chat",
                    model=model,
                    object="chat.completion.chunk",
                    choices=[
                        dict(
                            index=0,
                            delta=dict(
                                role="assistant",
                                tool_calls=[dict(index=0, id="call_probe", type="function", function=fn)],
                            ),
                            finish_reason="tool_calls",
                        )
                    ],
                    usage=dict(prompt_tokens=3, completion_tokens=2, total_tokens=5),
                ),
                sse=True,
            )
        n = 61000 if stream and large else 3
        if stream:
            large = False
        return self.send(
            dict(
                id="chat",
                model=model,
                object="chat.completion.chunk" if stream else "chat.completion",
                choices=[
                    {
                        "index": 0,
                        "delta" if stream else "message": dict(role="assistant", content="probe-success"),
                        "finish_reason": "stop",
                    }
                ],
                usage=dict(prompt_tokens=n, completion_tokens=2, total_tokens=n + 2),
            ),
            sse=stream,
        )


def exercise(work, env, port, key, model, ws=False):
    import queue

    global large, call_tool
    folder = work / ("probe-" + str(ws) + model.split("/")[-1])
    folder.mkdir()
    cwd = folder / "empty"
    cwd.mkdir()
    (folder / "config.toml").write_text(f'''model_auto_compact_token_limit = 50000
model_provider = "cpa"
model = "{model}"
approval_policy = "never"
sandbox_mode = "read-only"
check_for_update_on_startup = false
[model_providers.cpa]
name = "CPA"
base_url = "http://127.0.0.1:{port}/v1"
wire_api = "responses"
requires_openai_auth = false
env_key = "CPA_FIXTURE_KEY"
supports_websockets = {str(ws).lower()}
request_max_retries = 0
stream_max_retries = 0
[model_providers.cpa.capabilities]
remote_compaction = "v2"
''')
    childenv = dict(
        env,
        CODEX_HOME=str(folder),
        HOME=str(folder),
        CPA_FIXTURE_KEY=key,
        ALL_PROXY="http://127.0.0.1:1",
        RUST_LOG="error",
    )
    sub = subprocess.Popen(
        ["codex", "app-server", "--stdio", "--strict-config"],
        env=childenv,
        cwd=cwd,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        bufsize=1,
    )
    events = queue.Queue()

    def read():
        for line in sub.stdout:
            events.put(json.loads(line))
        events.put(None)

    threading.Thread(target=read, daemon=True).start()
    finished = []

    def wait(f):
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            msg = events.get(timeout=max(deadline - time.monotonic(), 0.1))
            if msg is None:
                raise RuntimeError("unexpected end")
            method = msg.get("method")
            if method == "error" or "error" in msg:
                print("Client transport error, details suppressed")
                raise RuntimeError("protocol issue")
            if method == "item/tool/call":
                assert msg["params"]["tool"] == "fixture_lookup"
                sub.stdin.write(
                    json.dumps(
                        dict(
                            id=msg["id"],
                            result=dict(
                                success=True, contentItems=[dict(type="inputText", text="fixture-result")]
                            ),
                        )
                    )
                    + "\n"
                )
                sub.stdin.flush()
            if method == "item/completed":
                finished.append(msg["params"]["item"]["type"])
            if method == "turn/completed":
                assert msg["params"]["turn"]["status"] == "completed"
            if f(msg):
                return msg
        raise TimeoutError()

    def send(i, name, **params):
        m = dict(jsonrpc="2.0", method=name, params=params)
        if i:
            m["id"] = i
        sub.stdin.write(json.dumps(m) + "\n")
        sub.stdin.flush()
        if i:
            return wait(lambda x: x.get("id") == i)["result"]

    try:
        send(
            1,
            "initialize",
            clientInfo=dict(name="cpa_local", title="local-probe", version="1.0"),
            capabilities=dict(experimentalApi=True),
        )
        send(None, "initialized")
        tid = send(
            2,
            "thread/start",
            model=model,
            modelProvider="cpa",
            cwd=str(cwd),
            approvalPolicy="never",
            sandbox="read-only",
            ephemeral=True,
            dynamicTools=[
                dict(
                    type="function",
                    name="fixture_lookup",
                    description="local lookup",
                    inputSchema=dict(type="object"),
                )
            ],
        )["thread"]["id"]
        # Dynamic tool result, two manual checkpoints, switch virtual model,
        # exceed the test threshold, then observe the automatic checkpoint.
        for i in range(6):
            records.clear()
            trans.clear()
            wire.clear()
            finished.clear()
            if i in (1, 2):
                send(3 + i, "thread/compact/start", threadId=tid)
            else:
                large = i == 4
                call_tool = i == 0
                next_model = (
                    "copilot/fusion-high" if model.endswith("standard") else "copilot/fusion-standard"
                )
                send(
                    3 + i,
                    "turn/start",
                    threadId=tid,
                    model=model if i < 3 else next_model,
                    input=[dict(type="text", text="Mock request " + str(i), text_elements=[])],
                )
            wait(lambda x: x.get("method") == "turn/completed")
            print("CLI", model, ws, i, finished, [(x[0], x[1]) for x in records], any(trans), flush=True)
            if i == 0:
                assert any(b"call_probe" in b and b"fixture-result" in b for b in wire)
            if i in (1, 2):
                assert (
                    finished[-1] == "contextCompaction"
                    and len(records) == 1
                    and records[0][1] == ("codex" if mode == "default" else mode)
                    and not records[0][2]
                )
                if i == 1:
                    assert b"fixture-result" in wire[0]
                else:
                    assert any(trans)
            if i == 3:
                assert any(trans) and "agentMessage" in finished
                assert records[0][0] == ("/auto" if next_model.endswith("standard") else "/model/fusion")
            if i == 4:
                auto = "contextCompaction" in finished
            if i == 5:
                assert (
                    (auto or "contextCompaction" in finished) and any(trans) and "agentMessage" in finished
                )
    finally:
        sub.terminate()
        try:
            sub.wait(timeout=4)
        except subprocess.TimeoutExpired:
            sub.kill()
            sub.wait()


def check(up, which, base):
    with tempfile.TemporaryDirectory(dir=Q) as d:
        r = P(d)
        auth = r / "auths"
        auth.mkdir()
        name = base + (".dylib" if sys.platform == "darwin" else ".so")
        assert (Q / which / name).is_file(), "missing local Copilot library"
        with socket.socket() as sock:
            sock.bind((H, 0))
            port = sock.getsockname()[1]
        api, admin = (secrets.token_hex(16), secrets.token_hex(16))
        (auth / "fixture.json").write_text(
            json.dumps(dict(type="copilot", auth_mode="github_token", github_token=secrets.token_hex(20)))
        )
        url = "http://127.0.0.1:" + str(up.server_port)
        cfg = r / "config.yaml"
        custom = (
            "client:\n  codex:\n    compaction:\n      prompt-profile: codex\n      summary-prompt: probe-custom-72\n      summary-prefix: probe-prefix-72\n"
            if mode == "custom"
            else ""
        )
        if mode == "legacy":
            custom = "client:\n  codex:\n    compaction:\n      prompt-profile: legacy\n"
        cfg.write_text(f'''config-version: 8
server:
  host: "{H}"
  port: {port}
management:
  allow-remote: false
  secret-key: "{admin}"
  disable-control-panel: true
  disable-auto-update-panel: true
oauth:
  auth-dir: "{auth}"
observability:
  usage:
    usage-statistics-enabled: true
    usage-detail-max-records: 0
access:
  api-keys: ["{api}"]
{custom}plugins:
  enabled: true
  dir: "{Q / which}"
  configs:
    {base}:
      enabled: true
      permissions:
        auth-read: true
      github_endpoint: "{url}"
      github_api_endpoint: "{url}"
      copilot_api_endpoint: "{url}"
''')

        def request(path, data=None, idx=0):
            conn = http.client.HTTPConnection(H, port, timeout=9)
            try:
                key = admin if "/management/" in path else api
                conn.request(
                    "GET" if data is None else "POST",
                    path,
                    None if data is None else json.dumps(data),
                    {
                        "Authorization": f"Bearer {key}",
                        "Content-Type": "application/json",
                        "Session-Id": "synthetic-" + str(idx),
                    },
                )
                out = conn.getresponse()
                return (out.status, out.read())
            finally:
                conn.close()

        env = dict(
            HOME=d,
            TMPDIR=d,
            PATH=os.environ["PATH"],
            WRITABLE_PATH=d,
            NO_PROXY="localhost,127.0.0.1",
            HTTPS_PROXY="http://127.0.0.1:1",
            HTTP_PROXY="http://127.0.0.1:1",
        )
        seen.clear()
        with (r / "log").open("wb") as log:
            p = subprocess.Popen(
                [str(Q / "core"), "--config", str(cfg), "--local-model", "--no-browser"],
                env=env,
                cwd=r,
                stdout=log,
                stderr=subprocess.STDOUT,
            )
            try:
                ids = []
                for _ in range(100):
                    if p.poll() != None:
                        break
                    try:
                        code, data = request("/v1/models")
                        if code == 200:
                            ids = [m["id"] for m in json.loads(data).get("data", [])]
                        if all((m in ids for m in all_models)):
                            break
                    except OSError:
                        pass
                    time.sleep(0.07)
                print(
                    "available",
                    len(ids),
                    "expected",
                    set(all_models).issubset(ids),
                    "local_mock",
                    collections.Counter(seen),
                )
                if not set(all_models).issubset(ids):
                    print(
                        "startup",
                        p.poll(),
                        "models",
                        ids[:10],
                        "log indicators",
                        re.findall(
                            "(?i)loaded|registered|unsupported|invalid|failed|error|unknown|denied|missing|plugin disabled|skipped",
                            (r / "log").read_text(errors="replace"),
                        )[:24],
                    )
                    raise AssertionError("catalog unavailable")
                for model in all_models[-3:]:
                    exercise(r, env, port, api, model, False)
                handshakes = []

                class Tunnel(http.server.BaseHTTPRequestHandler):
                    def log_message(self, *a):
                        pass

                    def do_GET(self):
                        import select

                        self.close_connection = True
                        self.connection.settimeout(15)
                        with socket.create_connection((H, port), timeout=8) as proxy:
                            raw = (
                                f"GET {self.path} HTTP/1.1\r\n"
                                + "".join((f"{k}: {v}\r\n" for k, v in self.headers.items()))
                                + "\r\n"
                            )
                            proxy.sendall(raw.encode())
                            received = proxy.recv(65536)
                            if received.startswith(b"HTTP/1.1 101"):
                                handshakes.append(True)
                            self.connection.sendall(received)
                            try:
                                while True:
                                    reads, _, _ = select.select([proxy, self.connection], [], [], 17)
                                    if not reads:
                                        break
                                    for src in reads:
                                        b = src.recv(65536)
                                        if not b:
                                            return
                                        (self.connection if src == proxy else proxy).sendall(b)
                            except OSError:
                                pass

                with http.server.ThreadingHTTPServer((H, 0), Tunnel) as relay:
                    threading.Thread(target=relay.serve_forever, daemon=True).start()
                    try:
                        for model in all_models[-3:]:
                            exercise(r, env, relay.server_port, api, model, True)
                    finally:
                        relay.shutdown()
                print("Successful WS handshakes", len(handshakes), "HTTP POST fallback disallowed")
                assert len(handshakes) >= 3
                for _ in range(100):
                    st, b = request("/v0/management/usage")
                    assert st == 200
                    stats = json.loads(b)["usage"]
                    if stats["total_requests"] >= 48:
                        break
                    time.sleep(0.05)
                print("usage", stats["total_requests"], stats["failure_count"])
                details = [
                    d for a in stats["apis"].values() for m in a["models"].values() for d in m["details"]
                ]
                counts = collections.Counter(
                    (d["execution"]["request_kind"], d["execution"]["client_transport"]) for d in details
                )
                print("observed", counts)
                for d in details:
                    e = d["execution"]
                    assert d["auth_index"] and d["upstream_transport"] == "http"
                    if e["request_kind"] == "compaction":
                        assert (
                            e["compaction_mode"] == "cpa"
                            and e["planning_requests"] == 0
                            and e["inference_requests"] == 1
                            and e["summary_model"] in models
                        )
                    else:
                        assert e["inference_requests"] == 1 and e["planning_requests"] in (0, 1)
                assert stats["failure_count"] == 0 and len(details) == stats["total_requests"] == 48
                for transport in ["sse", "websocket"]:
                    assert counts["compaction", transport] == 9 and counts["inference", transport] == 15
                print(
                    "PASS CLI",
                    mode,
                    "ordinary+compact+replay",
                    len(handshakes),
                    "WS",
                    len(details),
                    "requests",
                )
            finally:
                p.terminate()
                try:
                    p.wait(timeout=6)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()


with http.server.ThreadingHTTPServer((H, 0), Mock) as server:
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        check(server, "release", "cpa-provider-copilot")
    finally:
        server.shutdown()
