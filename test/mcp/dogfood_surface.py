"""Exercise a built CLI and the native provider config writers with disposable state."""

import argparse
import json
import os
from pathlib import Path
import select
import shutil
import subprocess
import tempfile
import time
import tomllib


CORE = set("""
wingthing_capabilities wing_list agent_run agent_start agent_status agent_wait
agent_wait_any agent_result agent_steer agent_stop agent_runs
""".split())


def tool(name, arguments=None):
    return "tools/call", {"name": name, "arguments": arguments or {}}


class MCP:
    def __init__(self, process):
        self.process = process
        self.id = 0

    def call(self, method, params=None):
        self.id += 1
        request = {"jsonrpc": "2.0", "id": self.id, "method": method}
        if params is not None:
            request["params"] = params
        self.process.stdin.write(json.dumps(request).encode() + b"\n")
        self.process.stdin.flush()
        assert select.select([self.process.stdout], [], [], 15)[0], request
        wire = self.process.stdout.readline(262144)
        response = json.loads(wire)
        assert response["id"] == self.id, response
        return response, len(wire)


def profile(binary, env, variant):
    options = [] if variant == "default" else ["--profile", variant]
    with subprocess.Popen([binary, "mcp", "stdio", *options], env=env,
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as process:
        mcp = MCP(process)
        init, _ = mcp.call("initialize", {"protocolVersion": "2025-06-18"})
        assert init["result"]["protocolVersion"] == "2025-06-18", init
        listing, size = mcp.call("tools/list")
        names = {entry["name"] for entry in listing["result"]["tools"]}
        capabilities, _ = mcp.call(*tool("wingthing_capabilities"))
        contract = capabilities["result"]["structuredContent"]["control_contract"]
        assert set(contract["operations"]) == names, contract
        old, _ = mcp.call(*tool("agent_list"))
        if variant == "core":
            assert names == CORE, names
            assert old["error"]["code"] == -32602, old
            listed, _ = mcp.call(*tool("agent_runs"))
            assert listed["result"]["structuredContent"]["runs"] == [], listed
        else:
            assert CORE | {"agent_list", "terminal_list", "conversation_read"} <= names, names
            assert old["result"]["structuredContent"]["runs"] == [], old
        print(f"{variant} tools/list: {len(names)} tools, {size} bytes (JSON-RPC response including newline)")
        process.stdin.close()
        assert process.wait(timeout=10) == 0
        return listing, size


def codex_tool_call(project, env):
    # Make an independent call through the provider using the installed config.
    with subprocess.Popen(["codex", "app-server", "--listen", "stdio://"],
                          cwd=project, env=env, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, bufsize=0) as process:
        def send(message):
            process.stdin.write(json.dumps(message).encode() + b"\n")

        def call(request_id, method, params):
            send({"id": request_id, "method": method, "params": params})
            deadline = time.monotonic() + 15
            while time.monotonic() < deadline and select.select(
                    [process.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                wire = process.stdout.readline()
                assert wire, f"Codex exited while handling {method}"
                response = json.loads(wire)
                if response.get("id") == request_id:
                    return response
            raise AssertionError(f"Codex did not respond to {method}")

        try:
            assert "result" in call(1, "initialize", {"clientInfo": {
                "name": "wingthing-fixture", "version": "1",
            }})
            send({"method": "initialized"})
            thread = call(2, "thread/start", {"cwd": str(project), "ephemeral": True})
            assert "result" in thread, thread
            thread_id = thread["result"]["thread"]["id"]
            return call(3, "mcpServer/tool/call", {
                "threadId": thread_id, "server": "wingthing",
                "tool": "wingthing_capabilities", "arguments": {},
            })
        finally:
            try:
                process.communicate(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.communicate()


def codex_smoke(binary, env, base=False):
    fixtures = [
        ("tool_timeout_sec 0.0", binary, "tool_timeout_sec = 0.0", "timed out"),
        ("defaults", binary, "", ""),
        ("tool_timeout_sec 0.000001", binary, "tool_timeout_sec = 0.000001", "timed out"),
        ("startup_timeout_sec 0.0", binary, "startup_timeout_sec = 0.0", "startup_timeout_sec"),
        ("/bin/false override", "/bin/false", "", "startup failed"),
    ]
    if base:
        fixtures = fixtures[:1]
    for index, (name, command, override, cause) in enumerate(fixtures):
        project = Path(env["HOME"]) / f"codex-project-{index}"
        (project / ".codex").mkdir(parents=True)
        subprocess.run(["git", "init", "--quiet", str(project)], env=env, check=True)
        codex_home = Path(env["HOME"]) / f"codex-home-{index}"
        codex_home.mkdir()
        (codex_home / "config.toml").write_text(
            f'[projects.{json.dumps(str(project))}]\ntrust_level = "trusted"\n')
        if cause:
            # Codex validates the transport in the project layer itself.
            (project / ".codex" / "config.toml").write_text(
                f'[mcp_servers.wingthing]\ncommand = {json.dumps(command)}\n'
                'args = ["mcp", "stdio", "--client", "codex"]\n'
                f'{override}\n'
                f'[mcp_servers.wingthing.env]\nWINGTHING_DIR = {json.dumps(env["WINGTHING_DIR"])}\n')
        fixture_env = {**env, "CODEX_HOME": str(codex_home)}
        installed = subprocess.run([binary, "mcp", "install", "codex"], cwd=project, env=fixture_env,
                                   capture_output=True, text=True, timeout=45)
        output = installed.stderr if installed.returncode else installed.stdout
        lines = output.strip().splitlines()
        if len(lines) > 1 and installed.returncode:
            print(output.strip(), flush=True)
        print(f"{name}: installer exit {installed.returncode}, last line: {lines[-1] if lines else '(empty)'}",
              flush=True)
        if index == 0:
            response = codex_tool_call(project, fixture_env)
            print(f"{name}: native Codex call: {json.dumps(response)}", flush=True)
            assert "timed out" in response["error"]["message"].lower(), response
        if cause and not base:
            assert installed.returncode != 0 and "MCP smoke failed" in installed.stderr, installed
            assert cause in installed.stderr.lower(), installed
            assert "MCP smoke passed" not in installed.stdout, installed
        else:
            assert installed.returncode == 0 and "MCP smoke passed" in installed.stdout, installed
    if base:
        return

    absent_state = Path(env["WINGTHING_DIR"]).with_name("absent")
    absent_state.mkdir()
    absent_codex_home = Path(env["HOME"]) / "codex-home-absent"
    absent_codex_home.mkdir()
    unavailable = {**env, "WINGTHING_DIR": str(absent_state), "CODEX_HOME": str(absent_codex_home)}
    smoke_failure = subprocess.run([binary, "mcp", "install", "codex"], env=unavailable,
                                   cwd=env["HOME"], capture_output=True, text=True, timeout=45)
    assert smoke_failure.returncode != 0 and "MCP smoke failed" in smoke_failure.stderr, smoke_failure
    last_line = smoke_failure.stderr.strip().splitlines()[-1]
    print(f"no running wing: installer exit {smoke_failure.returncode}, last line: {last_line}", flush=True)
    assert "MCP smoke passed" not in smoke_failure.stdout, smoke_failure
    assert not any(absent_state.iterdir()), "Codex smoke started a wing"


def install(binary, env):
    fixtures = Path(__file__).resolve().parent
    configs = {
        "claude": (Path(env["CLAUDE_CONFIG_DIR"]) / ".claude.json", "mcpServers", json.loads),
        "codex": (Path(env["CODEX_HOME"]) / "config.toml", "mcp_servers", tomllib.loads),
    }
    for provider, (path, key, parse) in configs.items():
        path.parent.mkdir()
        shutil.copyfile(fixtures / f"{provider}-config{path.suffix}", path)
        before = path.read_bytes()
        args = [binary, "mcp", "install", provider]
        dry = subprocess.check_output([*args, "--dry-run"], cwd=env["HOME"], env=env, text=True, timeout=15)
        assert f"'--client' '{provider}'" in dry, dry
        assert path.read_bytes() == before, f"dry-run changed {path}"
        print(f"{provider} dry-run left config unchanged: {dry.strip()}")
        installed = subprocess.check_output(args, cwd=env["HOME"], env=env, text=True, timeout=30)
        assert "MCP smoke passed (initialize and wingthing_capabilities)" in installed, installed
        servers = parse(path.read_text())[key]
        assert servers["fixture-existing"] == parse(before.decode())[key]["fixture-existing"], servers
        server = servers["wingthing"]
        assert server["command"] == binary, server
        assert server["args"] == ["mcp", "stdio", "--client", provider], server
        assert server["env"]["WINGTHING_DIR"] == env["WINGTHING_DIR"], server
        print(installed.strip())
        print(f"{path}: {json.dumps(server, sort_keys=True)}")

    # A project-local entry wins over the new user registration in Claude.
    project = Path(env["HOME"]) / "shadow-project"
    project.mkdir()
    shadow_env = {**env, "CLAUDE_CONFIG_DIR": str(Path(env["HOME"]) / ".claude-shadow")}
    subprocess.run(["claude", "mcp", "add", "--scope", "local", "wingthing", "--", "/bin/false"],
                   cwd=project, env=shadow_env, check=True, capture_output=True, text=True, timeout=15)
    shadow = subprocess.run([binary, "mcp", "install", "claude"], cwd=project, env=shadow_env,
                            capture_output=True, text=True, timeout=45)
    assert shadow.returncode != 0 and "Claude did not connect to the installed user server" in shadow.stderr, shadow
    assert "MCP smoke passed" not in shadow.stdout, shadow
    assert "Scope: Local config" in shadow.stderr and "Failed to connect" in shadow.stderr, shadow.stderr
    print(f"claude shadowed by local server: exit {shadow.returncode}, {shadow.stderr.strip()}")

    codex_smoke(binary, env)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("check", choices=["install", "profiles", "codex-smoke", "codex-smoke-base"])
    parser.add_argument("binary", type=lambda path: str(Path(path).resolve()))
    parser.add_argument("scratch", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(dir=args.scratch.resolve(), prefix="mcp-") as folder:
        root = Path(folder)
        home, state = root / "home", root / "state"
        home.mkdir(mode=0o700)
        state.mkdir(mode=0o700)
        env = {**os.environ, "HOME": str(home), "WINGTHING_DIR": str(state),
               "CODEX_HOME": str(home / ".codex"), "CLAUDE_CONFIG_DIR": str(home / ".claude"),
               "XDG_CONFIG_HOME": str(home / ".config"), "XDG_DATA_HOME": str(home / ".local/share"),
               "XDG_CACHE_HOME": str(home / ".cache"), "XDG_STATE_HOME": str(home / ".local/state"),
               "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "CODEX_TELEMETRY_DISABLED": "1"}
        for key in ("WINGTHING_PREVIEW_DIR", "WT_MCP_CLIENT", "WT_MCP_NO_AUTOSTART", "ANTHROPIC_API_KEY", "OPENAI_API_KEY",
                    "CODEX_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"):
            env.pop(key, None)
        with (root / "wing.log").open("w+") as log:
            wing = subprocess.Popen([args.binary, "wing", "start", "--local-only", "--foreground"],
                                    cwd=root, env=env, stdout=log, stderr=subprocess.STDOUT)
            try:
                deadline = time.monotonic() + 15
                while not ((state / "control.sock").is_socket() or (state / "control.socket-path").is_file()):
                    if wing.poll() is not None or time.monotonic() > deadline:
                        log.seek(0)
                        raise RuntimeError(f"fixture wing failed to start:\n{log.read()}")
                    time.sleep(0.05)
                if args.check == "install":
                    install(args.binary, env)
                elif args.check in {"codex-smoke", "codex-smoke-base"}:
                    codex_smoke(args.binary, env, base=args.check == "codex-smoke-base")
                else:
                    default = profile(args.binary, env, "default")
                    full = profile(args.binary, env, "full")
                    core = profile(args.binary, env, "core")
                    assert default == full and core[1] < full[1], (full[1], core[1])
            finally:
                wing.terminate()
                wing.wait(timeout=10)


if __name__ == "__main__":
    main()
