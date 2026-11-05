import importlib.util
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("install_loop", Path(__file__).with_name("install-loop.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


class InstallLoopTests(unittest.TestCase):
    def test_terminal_has_a_valid_size_before_cli_start(self):
        child = fixture.Terminal([sys.executable, "-c",
                                  "import os, tty; tty.setraw(0); "
                                  "print('SIZE=%dx%d' % os.get_terminal_size(), flush=True); "
                                  "assert os.read(0, 2) == b'\\x02q'"], os.environ, Path.cwd())
        try:
            child.expect(b"SIZE=80x24")
            child.detach()
        finally:
            if child.process.poll() is None:
                child.process.kill()
                child.process.wait()
                os.close(child.fd)

    def test_percentiles_use_nearest_rank_and_exclude_failures(self):
        runs = [{"run": str(i), "passed": True, "steps_ms": {"install": i}, "log": str(i)}
                for i in range(1, 21)]
        runs.append({"run": "broken", "passed": False, "steps_ms": {"install": 999}, "log": "broken.log"})
        report = fixture.summarize(runs, 21)
        self.assertEqual(report["pass_count"], 20)
        self.assertEqual(report["steps_ms"]["install"], {"samples": 20, "p50": 10, "p95": 19})
        self.assertEqual(report["failures"], [{"run": "broken", "log": "broken.log"}])

    def test_empty_or_failed_runs_cannot_claim_successful_samples(self):
        for runs in [[], [{"passed": False, "run": "1", "log": "1.log"}]]:
            report = fixture.summarize(runs, 50)
            self.assertEqual(report["pass_count"], 0)
            self.assertEqual(report["steps_ms"], {})

    def test_inventory_observes_live_process_and_exclusion(self):
        namespace = os.readlink("/proc/self/ns/pid")
        owned = fixture.owned_processes(namespace)
        self.assertIn(os.getpid(), [item["pid"] for item in owned])
        self.assertNotIn(os.getpid(), [item["pid"] for item in
                                     fixture.owned_processes(namespace, exclude=(os.getpid(),))])

    def test_marker_wait_handles_both_already_ready_and_event_delivery(self):
        with tempfile.TemporaryDirectory() as root:
            marker = Path(root) / "ready"
            events = fixture.DirectoryEvents(root)
            child = subprocess.Popen([sys.executable, "-c",
                                      "import sys; from pathlib import Path; "
                                      "sys.stdin.buffer.read(1); Path(sys.argv[1]).touch(); "
                                      "sys.stdin.buffer.read(1)", str(marker)], stdin=subprocess.PIPE)
            fd = os.pidfd_open(child.pid)
            try:
                child.stdin.write(b"1")
                child.stdin.flush()
                events.wait(marker.exists, fd)
                events.wait(marker.exists, fd)
            finally:
                child.stdin.close()
                child.wait()
                os.close(fd)
                events.close()

    def test_process_exit_fails_readiness_instead_of_hanging(self):
        with tempfile.TemporaryDirectory() as root:
            child = subprocess.Popen([sys.executable, "-c", "pass"])
            fd = os.pidfd_open(child.pid)
            events = fixture.DirectoryEvents(root)
            try:
                with self.assertRaisesRegex(RuntimeError, "egg exited"):
                    events.wait(lambda: False, fd)
            finally:
                child.wait()
                os.close(fd)
                events.close()


if __name__ == "__main__":
    unittest.main()
