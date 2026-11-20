#!/usr/bin/env python3
"""Offline installed-CLI journeys, with event-driven waits and PID ownership proof.

The outer supervisor survives the deliberate SIGKILL test. Each worker is PID 1
in fresh user/PID/network namespaces; killing any supervisor kills its children
and the namespace, including daemonized eggs. No host privileges are needed.
"""
import argparse
import ctypes
import fcntl
import hashlib
import http.server
import json
import math
import os
from pathlib import Path
import platform
import pty
import select
import signal
import ssl
import struct
import subprocess
import sys
import tempfile
import termios
import time
import traceback

REPO = Path(__file__).resolve().parent.parent
LIBC = ctypes.CDLL(None, use_errno=True)


def emit(event, **values):
    print(json.dumps(dict(event=event, **values)), flush=True)


def write_json(path, value):
    Path(path).write_text(json.dumps(value, indent=2) + "\n")


def sha256(path):
    with open(path, "rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def parent_death(parent):
    def arm():
        if LIBC.prctl(1, signal.SIGKILL, 0, 0, 0) != 0:
            os._exit(125)
        if os.getppid() != parent:
            os._exit(125)
    return arm


def owned_processes(namespace, exclude=()):
    """Read the host proc view; keep both host and namespace PIDs for signalling."""
    result = []
    for entry in Path("/proc").iterdir():
        if not entry.name.isdecimal():
            continue
        try:
            if os.readlink(entry / "ns/pid") != namespace:
                continue
            fields = (entry / "status").read_text().splitlines()
            pid = int(next(x for x in fields if x.startswith("NSpid:")).split()[-1])
            if pid in exclude:
                continue
            result.append({"host_pid": int(entry.name), "pid": pid,
                           "command": (entry / "comm").read_text().strip()})
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
    return sorted(result, key=lambda item: item["host_pid"])


def wait_exits(fds):
    pending = set(fds)
    while pending:
        ready, _, _ = select.select(list(pending), [], [])
        pending.difference_update(ready)


class DirectoryEvents:
    """Subscribe before inspecting a marker, so a fast provider cannot race us."""
    def __init__(self, directory):
        self.fd = LIBC.inotify_init1(os.O_CLOEXEC)
        if self.fd < 0:
            raise OSError(ctypes.get_errno(), "inotify_init1")
        if LIBC.inotify_add_watch(self.fd, os.fsencode(directory), 0x100 | 0x80 | 0x8) < 0:
            self.close()
            raise OSError(ctypes.get_errno(), "inotify_add_watch")

    def wait(self, predicate, process_fd):
        while not predicate():
            ready, _, _ = select.select([self.fd, process_fd], [], [])
            if process_fd in ready:
                raise RuntimeError("egg exited before the provider's readiness event")
            os.read(self.fd, 65536)

    def close(self):
        os.close(self.fd)


class Terminal:
    def __init__(self, args, env, cwd):
        master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 80, 0, 0))

        def session():
            os.setsid()
            fcntl.ioctl(0, termios.TIOCSCTTY, 0)

        try:
            self.process = subprocess.Popen(args, stdin=slave, stdout=slave, stderr=slave,
                                            env=env, cwd=cwd, preexec_fn=session)
        finally:
            os.close(slave)
        self.fd = master
        self.output = b""

    def expect(self, marker):
        while marker not in self.output:
            try:
                chunk = os.read(self.fd, 65536)
            except OSError as error:
                raise RuntimeError(f"terminal closed before {marker!r}: {self.output!r}") from error
            if not chunk:
                raise RuntimeError(f"terminal EOF before {marker!r}: {self.output!r}")
            self.output += chunk
            emit("terminal", text=chunk.decode(errors="replace"))

    def send(self, value):
        os.write(self.fd, value)

    def detach(self):
        self.send(b"\x02q")
        code = self.process.wait()
        os.close(self.fd)
        if code:
            raise RuntimeError(f"detach exited {code}: {self.output!r}")


def serve(binary, root):
    asset = "wt-" + platform.system().lower() + "-" + {"x86_64": "amd64", "aarch64": "arm64"}[platform.machine()]
    digest = sha256(binary)

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            content = {
                "/dl/latest.json": b'{"tag_name":"v1.2.3"}',
                "/dl/v1.2.3/SHA256SUMS": f"{digest}  {asset}\n".encode(),
            }.get(self.path)
            if self.path == "/dl/v1.2.3/" + asset:
                self.send_response(200)
                self.send_header("Content-Length", str(binary.stat().st_size))
                self.end_headers()
                with binary.open("rb") as source:
                    while block := source.read(1024 * 1024):
                        self.wfile.write(block)
            elif content is not None:
                self.send_response(200)
                self.send_header("Content-Length", str(len(content)))
                self.end_headers()
                self.wfile.write(content)
            else:
                self.send_error(404)

    server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(root / "cert", root / "key")
    server.socket = context.wrap_socket(server.socket, server_side=True)
    print(server.server_port, flush=True)  # Bound and ready before the installer starts.
    server.serve_forever()


def worker(binary, kill_check):
    namespace = os.readlink("/proc/self/ns/pid")
    emit("namespace", namespace=namespace, uid=os.getuid())
    if os.getuid() == 0 or os.getpid() != 1:
        raise RuntimeError("worker requires an unprivileged PID namespace init")
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    interfaces = [line.split(":")[0].strip() for line in Path("/proc/net/dev").read_text().splitlines()[2:]]
    if interfaces != ["lo"]:
        raise RuntimeError(f"network namespace has non-loopback interfaces: {interfaces}")
    steps = {}

    def step(name, action):
        start = time.monotonic_ns()
        value = action()
        steps[name] = (time.monotonic_ns() - start) / 1_000_000
        emit("step", name=name, milliseconds=steps[name])
        return value

    scratch = Path(os.environ.get("WT_FIXTURE_SCRATCH", REPO / ".scratch"))
    scratch.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="i-", dir=scratch) as temporary:
        root = Path(temporary)
        for name in ["h", "s", "w", "t", "bin", "provider"]:
            (root / name).mkdir(mode=0o700)
        home, state, work = root / "h", root / "s", root / "w"
        # The only provider on PATH is the shared, source-controlled test fake.
        fake = root / "provider/codex"
        fake.write_text("#!" + sys.executable + "\n" + (REPO / "internal/testprovider/codex.py").read_text())
        fake.chmod(0o700)
        env = {"HOME": str(home), "WINGTHING_DIR": str(state),
               "WINGTHING_PREVIEW_DIR": str(state), "TMPDIR": str(root / "t"),
               "PATH": str(root / "provider") + ":/usr/bin:/bin", "TERM": "xterm-256color",
               "LANG": "C.UTF-8", "PYTHONDONTWRITEBYTECODE": "1"}
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-keyout", str(root / "key"), "-out", str(root / "cert"),
                        "-days", "1", "-subj", "/CN=localhost", "-addext",
                        "subjectAltName=DNS:localhost"], check=True, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, env=env)
        server = subprocess.Popen([sys.executable, __file__, "serve", str(binary), str(root)],
                                  stdout=subprocess.PIPE, text=True, env=env)
        port = int(server.stdout.readline())
        env.update(CURL_CA_BUNDLE=str(root / "cert"), WT_DOWNLOAD_BASE=f"https://localhost:{port}/dl",
                   WT_INSTALL_DIR=str(root / "bin"))
        installed = root / "bin/wt"
        egg_fd = None
        gate_fd = None
        events = None
        try:
            def install():
                subprocess.run(["sh", str(REPO / "scripts/install.sh")], env=env, check=True,
                               stdout=sys.stderr)
                if sha256(installed) != sha256(binary):
                    raise RuntimeError("installed binary differs from the locally built release")
            step("install", install)
            gate = work / ".fixture-completion-gate"
            os.mkfifo(gate, 0o600)
            gate_fd = os.open(gate, os.O_RDWR)
            events = DirectoryEvents(work)

            def start():
                terminal = Terminal([str(installed), "sandbox", "--unsandboxed", "--name", "install",
                                     "--cwd", str(work), "codex", "--", "-m", "fixture-model"], env, work)
                terminal.expect(b"Ask Codex to do anything")
                return terminal
            initial = step("start", start)
            egg_dirs = [entry for entry in (state / "eggs").iterdir() if entry.is_dir()]
            if len(egg_dirs) != 1:
                raise RuntimeError(f"expected one fresh session: {egg_dirs}")
            egg_dir = egg_dirs[0]
            egg_pid = int((egg_dir / "egg.pid").read_text())
            egg_fd = os.pidfd_open(egg_pid)
            step("detach", initial.detach)

            def reconnect():
                terminal = Terminal([str(installed), "attach", egg_dir.name], env, work)
                terminal.expect(b"Ask Codex to do anything")
                if int((egg_dir / "egg.pid").read_text()) != egg_pid:
                    raise RuntimeError("reattachment replaced the egg")
                terminal.send(b"fresh install reconnect\r")
                events.wait(lambda: Path(str(gate) + ".ready").exists(), egg_fd)
                # The shared fake creates this marker only after native SessionStart
                # and UserPromptSubmit hooks and opening this workspace's FIFO.
                os.write(gate_fd, b"\x01")
                return terminal
            attached = step("reattach", reconnect)
            if kill_check:
                emit("kill-ready", processes=owned_processes(namespace))
                # Supervisor kills unshare itself; no Python cleanup can help.
                signal.pause()
                raise RuntimeError("kill-check unexpectedly resumed")
            step("detach_again", attached.detach)

            def stop():
                subprocess.run([str(installed), "egg", "stop", egg_dir.name], check=True, env=env,
                               stdout=sys.stderr)
                wait_exits([egg_fd])  # Daemon shutdown, not just the stop RPC acknowledgement.
            step("stop", stop)

            def unavailable():
                refused = dict(env, WT_DOWNLOAD_BASE=f"https://localhost:{port}/unavailable")
                result = subprocess.run(["sh", str(REPO / "scripts/install.sh")], env=refused,
                                        capture_output=True, text=True)
                if result.returncode == 0 or result.stderr.strip() != "Unable to download a verified wt release; please try again later.":
                    raise RuntimeError(f"unavailable mirror contract: {result}")
                if sha256(installed) != sha256(binary):
                    raise RuntimeError("failed install changed the existing binary")
            step("unavailable", unavailable)
        finally:
            # Capture product diagnostics before disposing of this HOME and state.
            for log in state.glob("eggs/*/egg.log"):
                emit("egg-log", text=log.read_text()[-16000:])
            if events is not None:
                events.close()
            for fd in [egg_fd, gate_fd]:
                if fd is not None:
                    os.close(fd)
            server.terminate()
            server.wait()
            server.stdout.close()
        # PID 1 adopts detached eggs. Reap them before counting, including zombies.
        while True:
            try:
                pid, _ = os.waitpid(-1, os.WNOHANG)
                if pid == 0:
                    break
            except ChildProcessError:
                break
        remaining = owned_processes(namespace, exclude=(1,))
        if remaining:
            raise RuntimeError(f"owned processes survive stop: {remaining}")
        emit("result", steps_ms=steps, owned_after_stop=len(remaining), interfaces=interfaces,
             home=str(home), state=str(state), install=str(installed), egg_pid=egg_pid)


def isolated(binary, report, kill_check=False):
    result = {"passed": False, "kill_check": kill_check}
    # Adopt and reap the namespace init if its unshare parent is SIGKILLed.
    if LIBC.prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "PR_SET_CHILD_SUBREAPER")
    proc = subprocess.Popen(["unshare", "--user", "--map-current-user", "--keep-caps", "--net",
                             "--pid", "--fork", "--kill-child", "--mount-proc", sys.executable, __file__,
                             "worker", str(binary), *(["--kill-check"] if kill_check else [])],
                            stdout=subprocess.PIPE, text=True, preexec_fn=parent_death(os.getpid()))
    namespace = None
    fds = []
    killed = False

    def cancel(_number, _frame):
        proc.kill()
    previous = {s: signal.signal(s, cancel) for s in (signal.SIGTERM, signal.SIGINT)}
    try:
        for line in proc.stdout:
            print(line, end="", flush=True)
            message = json.loads(line)
            if message["event"] == "namespace":
                namespace = message["namespace"]
                result["uid"] = message["uid"]
            elif message["event"] == "result":
                result.update(message)
            elif message["event"] == "kill-ready" and kill_check:
                before = owned_processes(namespace)
                # Open stable handles before SIGKILL; never confuse PID reuse with survival.
                for item in before:
                    try:
                        fds.append(os.pidfd_open(item["host_pid"]))
                    except ProcessLookupError:
                        pass
                result["owned_before_kill"] = before
                commands = [item["command"] for item in before]
                if len(before) < 5 or commands.count("wt") < 2 or "codex" not in commands:
                    raise RuntimeError("kill proof requires the live worker, mirror, egg, provider and attachment")
                proc.kill()
                killed = True
        code = proc.wait()
        wait_exits(fds)
        while True:
            try:
                os.waitpid(-1, 0)
            except ChildProcessError:
                break
        remaining = owned_processes(namespace) if namespace else None
        result.update(exit_code=code, owned_between_runs=len(remaining) if remaining is not None else None)
        result["passed"] = (remaining == [] and
                            ((kill_check and killed and code == -signal.SIGKILL) or
                             (not kill_check and code == 0 and result.get("owned_after_stop") == 0)))
        write_json(report, result)
        return 0 if result["passed"] else 1
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        proc.stdout.close()
        for fd in fds:
            os.close(fd)
        for sig, handler in previous.items():
            signal.signal(sig, handler)


def summarize(runs, requested):
    steps = {}
    for run in runs:
        if run.get("passed"):
            for name, duration in run.get("steps_ms", {}).items():
                steps.setdefault(name, []).append(duration)
    stats = {}
    for name, durations in steps.items():
        durations.sort()
        stats[name] = {"samples": len(durations), "p50": durations[math.ceil(len(durations) * .50) - 1],
                       "p95": durations[math.ceil(len(durations) * .95) - 1]}
    return {"version": 1, "requested": requested, "pass_count": sum(r.get("passed", False) for r in runs),
            "steps_ms": stats, "runs": runs,
            "failures": [{"run": r["run"], "log": r["log"]} for r in runs if not r.get("passed")]}


def loop(count, evidence):
    evidence.mkdir(parents=True, exist_ok=True)
    binary = REPO / ".scratch/install-loop/wt"
    binary.parent.mkdir(parents=True, exist_ok=True)
    go = os.environ.get("GO", "go")
    subprocess.run([go, "build", "-p", "2", "-buildvcs=false", "-o", str(binary), "./cmd/wt"],
                   check=True, cwd=REPO)
    runs = []
    summary = summarize(runs, count)
    summary["binary_sha256"] = sha256(binary)
    summary["source_head"] = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=REPO, text=True).strip()

    def journey(label, kill=False):
        report, log = evidence / f"{label}.json", evidence / f"{label}.log"
        args = ["sh", str(REPO / "scripts/test-install-isolated.sh"), "--binary", str(binary),
                "--report", str(report)]
        if kill:
            args.append("--kill-check")
        with log.open("w") as output:
            child = subprocess.Popen(args, stdout=output, stderr=subprocess.STDOUT,
                                     preexec_fn=parent_death(os.getpid()))
            code = child.wait()
        result = json.loads(report.read_text()) if report.exists() else {"passed": False, "exit_code": code}
        result.update(log=log.name, run=label)
        if code:
            result["passed"] = False
        return result

    kill_result = journey("killed-run", kill=True)
    for number in range(1, count + 1):
        run = journey(f"run-{number:03d}")
        runs.append(run)
        summary.update(summarize(runs, count), kill_proof=kill_result)
        write_json(evidence / "install-loop.json", summary)
        print(f"{number}/{count}: {'PASS' if run['passed'] else 'FAIL'}; owned between runs={run.get('owned_between_runs')}", flush=True)
    return 0 if summary["pass_count"] == count and kill_result["passed"] else 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="mode", required=True)
    driver = sub.add_parser("loop")
    driver.add_argument("count", nargs="?", type=int, default=50)
    driver.add_argument("evidence", nargs="?", type=Path, default=Path("evidence"))
    single = sub.add_parser("isolated")
    single.add_argument("--binary", required=True, type=Path)
    single.add_argument("--report", required=True, type=Path)
    single.add_argument("--kill-check", action="store_true")
    for name in ["worker", "serve"]:
        child = sub.add_parser(name)
        child.add_argument("binary", type=Path)
        if name == "worker":
            child.add_argument("--kill-check", action="store_true")
        else:
            child.add_argument("root", type=Path)
    args = parser.parse_args()
    if args.mode == "loop":
        if args.count < 1:
            parser.error("N must be positive")
        return loop(args.count, args.evidence.resolve())
    if args.mode == "isolated":
        return isolated(args.binary.resolve(), args.report.resolve(), args.kill_check)
    if args.mode == "worker":
        worker(args.binary, args.kill_check)
    else:
        serve(args.binary, args.root)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:
        traceback.print_exc()
        sys.exit(1)
