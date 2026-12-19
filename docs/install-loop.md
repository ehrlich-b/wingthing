# Offline fresh-install journeys

Build the web assets first with `make web`, then run:

```sh
nice -n 10 sh scripts/test-install-loop.sh 50 ../evidence
```

The driver builds the local CLI once with `go build -p 2`. Set `GO` to select a
Go executable. Linux, unprivileged user/PID/network namespaces, Python 3.11+,
OpenSSL, curl, iproute2 and pidfds are required. It fails if isolation is
unavailable; there is no networked or privileged fallback.

Each journey installs that binary through the real installer, using a new
loopback HTTPS mirror and trusted disposable certificate. A fresh HOME, state,
install path and workspace contain no host credentials. The provider executable
comes from `internal/testprovider/codex.py`. The CLI starts it, detaches with
Ctrl+B Q, attaches to the same egg, and submits input. The fake's native-hook
and FIFO readiness event proves live input after reconnect, beyond replayed
terminal output. The CLI then detaches again and stops the egg.

The worker waits for daemon exit and reaps adopted children before asserting
zero owned processes. The outer supervisor also counts the PID namespace's
processes between runs. Before the counted journeys, a separate kill proof
SIGKILLs the namespace launcher while the mirror, egg, fake and attachment are
live. Parent-death signals and PID namespace teardown provide cleanup even
when Python cannot run a trap. A subreaper also collects the killed namespace
init, and a namespace-local proc mount keeps the CLI's process inventory valid.
This proof is required but is excluded from the
N successful journeys and latency samples. No block devices or modules are used.

`install-loop.json` contains the pass count, nearest-rank p50/p95 milliseconds
for each step, all per-run results, the kill proof and failure log references.
Every run also retains its JSON and log in the selected evidence directory.
Use a new evidence directory for each invocation to retain earlier failures.
Disposable successful HOME/state trees are cleaned after logs are captured;
a SIGKILL may leave its files, which cannot affect subsequent unique fixtures.
All synchronization uses readiness events and process handles, with no test
sleeps or elapsed-time pass criteria.

For a single journey with an already built binary:

```sh
nice -n 10 sh scripts/test-install-isolated.sh --binary ./wt --report ../single.json
```

The focused harness tests run with
`python3 -m unittest discover -s scripts -p test_install_loop.py -v`.
