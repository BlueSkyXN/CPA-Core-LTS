"""Exercise the installed plugin through CPA's public HTTP APIs with a local Ollama fixture."""
import base64
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import threading
import time
from collections import Counter
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import URLError
from urllib.request import ProxyHandler, Request, build_opener

PLUGIN = Path(__file__).resolve().parent
ROOT = PLUGIN.parents[2]
PLUGIN_ID = "cpa-provider-ollama-cloud"
MODEL = "fixture:chat"
ALIAS = "ollama-chat"
OPENER = build_opener(ProxyHandler({}))


def call(base, path, key, payload=None, *, method=None, revision=None):
    headers = {"Authorization": f"Bearer {key}", "Content-Type": "application/json"}
    if revision:
        headers["If-Match"] = revision
    body = json.dumps(payload).encode() if payload is not None else None
    with OPENER.open(Request(base + path, data=body, headers=headers, method=method), timeout=8) as response:
        return response.read()


def until(check, process):
    deadline = time.monotonic() + 25
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError("CPA exited during startup")
        try:
            result = check()
            if result:
                return result
        except URLError:
            pass
        time.sleep(0.1)
    raise AssertionError("timed out waiting for " + check.__name__)


class Ollama(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def respond(self, payload, content_type="application/json"):
        data = payload.encode() if isinstance(payload, str) else json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def authorized(self):
        if self.headers.get("Authorization") == "Bearer " + self.server.account_key:
            return True
        self.send_error(401)
        return False

    def do_GET(self):
        if self.path == "/api/tags":
            self.respond({"models": [{"model": MODEL}, {"name": "fixture:default"}, {"model": "fixture:force"}]})
        elif not self.authorized():
            return
        elif self.path == "/api/balance":
            self.respond({"included": {"balance_usd": 25, "allowance_usd": 50,
                                      "period": {"until": "2030-03-01T00:00:00Z"}},
                          "purchased": {"balance_usd": 8}})
        elif self.path == "/api/usage?range=7d":
            self.respond({"totals": {"request_count": 4, "usage_usd": 0.15, "input_tokens": 12,
                                     "cached_input_tokens": 3, "output_tokens": 5}})
        else:
            self.send_error(404)

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.send_error(404)
            return
        if not self.authorized():
            return
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.received.append(body)
        tool = {"id": "call_fixture", "type": "function",
                "function": {"name": "lookup", "arguments": '{"city":"X"}'}}
        use_tool = bool(body.get("tools"))
        message = {"role": "assistant", **({"tool_calls": [tool]} if use_tool else {"content": "hello"})}
        finish = "tool_calls" if use_tool else "stop"
        base = {"id": "chatcmpl-fixture", "model": body["model"], "created": 1700000000}
        if body.get("stream"):
            if use_tool:
                tool["index"] = 0
            def frame(delta, reason):
                return "data: " + json.dumps({**base, "object": "chat.completion.chunk", "choices": [
                    {"index": 0, "delta": delta, "finish_reason": reason}]}) + "\n\n"
            self.respond(frame(message, None) + frame({}, finish) + "data: [DONE]\n\n", "text/event-stream")
        else:
            self.respond({**base, "object": "chat.completion", "choices": [
                {"index": 0, "message": message, "finish_reason": finish}],
                "usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}})


def compare_chat(origin, proxy, upstream, client_key, proxy_model=MODEL, *, force_mapping=False):
    tool = {"type": "function", "function": {"name": "lookup",
            "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}
    for stream in (False, True):
        for with_tool in (False, True):
            request = {"messages": [{"role": "user", "content": "fixture"}], "stream": stream}
            if with_tool:
                request["tools"] = [tool]
            results = []
            for url, key, model in ((origin, upstream.account_key, MODEL), (proxy, client_key, proxy_model)):
                raw = call(url, "/v1/chat/completions", key, {**request, "model": model})
                expected_model = model if force_mapping else MODEL
                if stream:
                    events = [line[5:].strip() for line in raw.splitlines() if line.startswith(b"data:")]
                    assert events[-1] == b"[DONE]"
                    chunks = [json.loads(event) for event in events[:-1]]
                    assert chunks and all(chunk["model"] == expected_model for chunk in chunks)
                    results.append([chunk["choices"] for chunk in chunks])
                else:
                    completion = json.loads(raw)
                    assert completion["model"] == expected_model
                    counts = [completion["usage"][name] for name in ("prompt_tokens", "completion_tokens", "total_tokens")]
                    results.append((completion["choices"], counts))
            assert results[0] == results[1], "client-visible chat result differs"
            direct, proxied = upstream.received[-2:]
            for field in ("model", "messages", "tools"):
                assert direct.get(field) == proxied.get(field), f"upstream {field} differs"


def check_efforts(proxy, upstream, client, manager, replacement, local_alias, process):
    expected = Counter()

    def check(model, want, path="/v1/chat/completions", **fields):
        payload = {"model": model, **fields}
        if path == "/v1/responses":
            payload["input"] = "fixture"
        else:
            payload["messages"] = [{"role": "user", "content": "fixture"}]
        before = len(upstream.received)
        call(proxy, path, client, payload)
        assert len(upstream.received) == before + 1
        sent = upstream.received[-1]
        name = model.split("(")[0]
        assert sent["model"] == (MODEL if name in (replacement, local_alias) else name)
        levels = [value for value in (sent.get("reasoning_effort"), sent.get("reasoning", {}).get("effort"))
                  if value is not None]
        assert levels == [want], (path, model, levels, want)
        expected[want] += 1

    for effort in ("xhigh", "max"):
        check(replacement, effort, reasoning_effort=effort)
        check(local_alias, effort, reasoning_effort=effort, stream=True)
        check(f"{replacement}({effort})", effort)
        check(replacement, effort, "/v1/responses", reasoning={"effort": effort})
        check(replacement, effort, "/v1/messages", max_tokens=256, output_config={"effort": effort})
    check(replacement, "none", reasoning_effort="none")
    check(replacement, "max", reasoning={"effort": "max"}, reasoning_effort="low")
    check("fixture:default", "xhigh", stream=True)
    check("fixture:default", "max", reasoning_effort="max")
    check("fixture:force(xhigh)", "max", reasoning_effort="low")
    check("fixture:force", "max", "/v1/responses", reasoning={"effort": "low"})

    def recorded():
        snapshot = json.loads(call(proxy, "/v0/management/usage", manager))["usage"]
        actual = Counter(d["reasoning_effort"] for api in snapshot["apis"].values()
                         for model in api["models"].values() for d in model["details"] if d.get("reasoning_effort"))
        return actual == expected
    until(recorded, process)


def run(work, upstream):
    origin = f"http://127.0.0.1:{upstream.server_port}"
    ext = {"darwin": "dylib", "linux": "so"}[sys.platform]
    plugins, auths = work / "plugins", work / "auths"
    plugins.mkdir()
    auths.mkdir()
    subprocess.run(["go", "build", "-buildmode=c-shared", "-ldflags", f"-X main.cloudOrigin={origin}",
                    "-o", str(plugins / f"{PLUGIN_ID}.{ext}"), "."], cwd=PLUGIN / "go", check=True)
    binary = work / "cpa"
    subprocess.run(["go", "build", "-o", str(binary), "./cmd/server"], cwd=ROOT, check=True)
    with socket.socket() as port_probe:
        port_probe.bind(("127.0.0.1", 0))
        port = port_probe.getsockname()[1]
    manager, client = secrets.token_urlsafe(), secrets.token_urlsafe()
    proxy = f"http://127.0.0.1:{port}"
    config = work / "config.yaml"
    config.write_text(f"""host: "127.0.0.1"
port: {port}
auth-dir: {json.dumps(str(auths))}
remote-management:
  secret-key: "{manager}"
  disable-control-panel: true
api-keys: ["{client}"]
usage-statistics-enabled: true
reasoning-effort:
  - {{models: ["fixture:default"], mode: default, effort: xhigh}}
  - {{models: ["fixture:force"], mode: force, effort: max}}
  - {{models: ["ollama-account"], mode: follow}}
oauth-model-alias:
  ollama-cloud:
    - name: "{MODEL}"
      alias: "{ALIAS}"
      fork: true
      force-mapping: true
plugins:
  enabled: true
  dir: {json.dumps(str(plugins))}
  configs:
    {PLUGIN_ID}:
      enabled: true
""")
    # Only use the fixture configuration and credentials, including in developer shells.
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(
        ("MANAGEMENT_", "PGSTORE_", "GITSTORE_", "OBJECTSTORE_", "REDIS_"))}
    with subprocess.Popen([binary, "--config", config, "--local-model", "--no-browser"],
                          cwd=work, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as process:
        try:
            def registered():
                entries = json.loads(call(proxy, "/v8/management/plugins", manager))["plugins"]
                return next((p for p in entries if p["id"] == PLUGIN_ID and p["registered"]), None)
            plugin = until(registered, process)
            assert plugin["supports_quota"] and plugin["supports_auth"] and not plugin["supports_oauth"]
            logo = base64.b64encode((PLUGIN / "go" / "ollama.svg").read_bytes()).decode("ascii")
            assert plugin["logo"] == "data:image/svg+xml;base64," + logo
            call(proxy, "/v8/management/credentials?name=ollama-fixture.json", manager,
                 {"type": "ollama-cloud", "label": "Fixture", "api_key": upstream.account_key})

            def model_ids():
                return {m["id"] for m in json.loads(call(proxy, "/v1/models", client))["data"]}

            until(lambda: MODEL in model_ids(), process)
            assert ALIAS in model_ids(), "OAuth alias missing from the Ollama Cloud catalog"
            files = json.loads(call(proxy, "/v8/management/credentials", manager))["files"]
            account = next(f for f in files if f["name"] == "ollama-fixture.json")
            assert account["quota_plugin_id"] == PLUGIN_ID
            assert account["account_type"] == "oauth"
            assert upstream.account_key not in json.dumps(account)
            # The imported key has no refresh token. Bulk refresh should skip it.
            refresh = json.loads(call(proxy, "/v8/management/credentials/refresh", manager, {"all": True}))
            assert refresh["ok"] and not refresh["results"]
            quota = json.loads(call(proxy, f"/v8/management/plugins/{PLUGIN_ID}/quota", manager,
                                    {"auth_index": account["auth_index"]}))
            values = {metric["key"]: metric["value"] for metric in quota["summary"]}
            assert values["ollama_purchased_balance"] == 8 and values["ollama_requests_7d"] == 4
            assert quota["groups"][0]["buckets"][0]["remainingFraction"] == 0.5
            compare_chat(origin, proxy, upstream, client)
            compare_chat(origin, proxy, upstream, client, ALIAS, force_mapping=True)

            # Save a replacement alias through the same conditional PUT as the panel.
            path = "/v8/management/config/oauth/model-alias"
            headers = {"Authorization": f"Bearer {manager}"}
            with OPENER.open(Request(proxy + path, headers=headers), timeout=8) as response:
                revision = response.headers["ETag"]
                aliases = json.load(response)
            replacement = "ollama-replacement"
            aliases["ollama-cloud"] = [{"name": MODEL, "alias": replacement}]
            call(proxy, path, manager, aliases, method="PUT", revision=revision)
            until(lambda: replacement in model_ids(), process)
            assert {MODEL, ALIAS}.isdisjoint(model_ids())
            compare_chat(origin, proxy, upstream, client, replacement)

            local_alias = "ollama-account"
            call(proxy, "/v8/management/credentials/fields", manager, {
                "name": account["name"],
                "model_aliases": [{"name": MODEL, "alias": local_alias, "force-mapping": True}],
            }, method="PATCH")
            until(lambda: local_alias in model_ids(), process)
            compare_chat(origin, proxy, upstream, client, local_alias, force_mapping=True)

            def attributed_usage():
                raw = call(proxy, "/v0/management/usage", manager)
                assert upstream.account_key.encode() not in raw
                details = [d for api in json.loads(raw)["usage"]["apis"].values()
                           for model in api["models"].values() for d in model["details"]]
                # Each name was used with and without tools, in both stream modes.
                expected = {name: 4 for name in (MODEL, ALIAS, replacement, local_alias)}
                if len(details) < sum(expected.values()):
                    return False
                assert Counter(d.get("alias") for d in details) == expected
                assert all(d["auth_index"] == account["auth_index"] and d["source"] == account["name"]
                           and d["upstream_model"] == MODEL and not d["failed"] for d in details)
                return True
            until(attributed_usage, process)
            check_efforts(proxy, upstream, client, manager, replacement, local_alias, process)
        finally:
            process.terminate()
    print("PASS: credentials, aliases, effort policies, quota, attribution, Chat, Responses, Messages, tools and SSE")


if __name__ == "__main__":
    with ThreadingHTTPServer(("127.0.0.1", 0), Ollama) as server, tempfile.TemporaryDirectory() as directory:
        server.account_key = secrets.token_urlsafe()
        server.received = []
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            run(Path(directory), server)
        finally:
            server.shutdown()
