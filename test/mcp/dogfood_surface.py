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

    # A trusted Codex project can override individual fields of the user server.
    codex_project = Path(env["HOME"]) / "codex-shadow-project"
    (codex_project / ".codex").mkdir(parents=True)
    (codex_project / ".codex" / "config.toml").write_text(
        '[mcp_servers.wingthing]\ncommand = "/bin/false"\n')
    with (Path(env["CODEX_HOME"]) / "config.toml").open("a") as config:
        config.write(f'\n[projects.{json.dumps(str(codex_project))}]\ntrust_level = "trusted"\n')
    shadow = subprocess.run([binary, "mcp", "install", "codex"], cwd=codex_project, env=env,
                            capture_output=True, text=True, timeout=45)
    assert shadow.returncode != 0 and "Codex does not resolve to the installed Wingthing server" in shadow.stderr, shadow
    assert "MCP smoke passed" not in shadow.stdout, shadow
    print(f"codex shadowed by trusted project: exit {shadow.returncode}, {shadow.stderr.strip()}")

    # Codex applies this deadline even when every checked transport field matches.
    # A direct stdio smoke must not claim that the provider can initialize.
    for timeout in ("0.0", "0.001"):
        (codex_project / ".codex" / "config.toml").write_text(
            f'[mcp_servers.wingthing]\nstartup_timeout_sec = {timeout}\n')
        shadow = subprocess.run([binary, "mcp", "install", "codex"], cwd=codex_project, env=env,
                                capture_output=True, text=True, timeout=45)
        assert shadow.returncode != 0 and "customized startup_timeout_sec" in shadow.stderr, shadow
        assert "MCP smoke passed" not in shadow.stdout, shadow
        print(f"codex startup timeout {timeout}: exit {shadow.returncode}, {shadow.stderr.strip()}")

    unavailable = {**env, "WINGTHING_DIR": str(Path(env["WINGTHING_DIR"]) / "absent")}
    smoke_failure = subprocess.run([binary, "mcp", "install", "codex"], env=unavailable,
                                   cwd=env["HOME"], capture_output=True, text=True, timeout=30)
    assert smoke_failure.returncode != 0 and "MCP smoke failed" in smoke_failure.stderr, smoke_failure
    print(f"codex without a running fixture wing: exit {smoke_failure.returncode}, {smoke_failure.stderr.strip()}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("check", choices=["install", "profiles"])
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
        for key in ("WINGTHING_PREVIEW_DIR", "WT_MCP_CLIENT", "ANTHROPIC_API_KEY", "OPENAI_API_KEY",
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
