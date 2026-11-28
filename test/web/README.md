# Browser E2E tier — shared-roost org mode

`make e2e-web` runs the Paper shared-roost canary, legacy no-allowlist
compatibility canary, and hosted direct-only policy canary in Docker. Run
`WT_WEB_E2E_SUITE=org make e2e-web` for just the Paper org-mode journey. Set
`WT_WEB_E2E_OUT` to an absolute directory to retain results and screenshots
outside the checkout.

The Paper canary seeds a wing admin, two members with different role paths,
and an authenticated outsider. It opens the real Home, Machines, project
picker, and Session views and checks:

- shared machine visibility on desktop and mobile
- allowed launches, forbidden exact project paths, and cross-member session privacy
- sealed filesystem policy and isolated provider preferences
- encrypted terminal takeover, input, hand back, scrollback, and reconnect
- wing-verified Stop and absence of that exact session in a fresh browser
- account and organization visibility, enrollment denial, and MCP consent

The fixtures use throwaway sessions seeded directly into roost.db and a
self-contained `canary-agent` executable installed as `claude`. Role folders
have their own `egg.yaml`. The containers share an internal Docker network,
and the browser connects to the roost over plain HTTP to exercise an insecure
origin.

The browser image installs Playwright from `web/package-lock.json` using
`npm ci`. When `PLAYWRIGHT_BROWSERS_PATH` is set, the runner mounts that
Chromium cache read-only. Otherwise the image installs the matching headless
Chromium. Results, screenshots, and roost logs land in `test/web/out/` by
default. Any failed assertion exits nonzero.

`deployed-org.mjs` is the corresponding live-roost canary. It takes four
short-lived session tokens from the environment and verifies the public TLS
endpoint, org identity/role path filtering, mobile layout, the full encrypted
terminal open/detach/reattach/end lifecycle, and the no-enrollment-allowlist
backward-compatibility contract. It records the one terminal ID it creates in
`deployed-org-results.json`, allowing the operator to clean up precisely after
an interrupted run. It does not create or modify database records itself.

CI normally uses Playwright's bundled Chromium. A live operator can set
`WT_E2E_CHROMIUM_EXECUTABLE` to an installed Chrome or Chromium executable to
avoid downloading a browser.

For isolated visual review without a provider, run
`python3 test/web/inventory-fixture.py`, then start the frontend with
`npm --prefix web run dev -- --host 127.0.0.1 --port 8264` and open
`http://127.0.0.1:8264/app/fixtures/session-inventory.html` in an owned browser tab.
The fixture uses the real app markup and inventory renderer, with synthetic
parent/child, unknown-provider, attention and offline rows. Search, filters,
keyboard focus, details and simulated WSL disconnect/reconnect work; every
runtime action is disabled. Its screenshot is visual evidence only, not proof
of live launch, approval, attachment or reconnect behavior. The generated HTML
is ignored and rebuilt from the current app markup.

Frontend session content uses `[wing_id, session_id]` references. Terminal text
and thumbnails read/write only `v2` cache keys; old bare-ID content remains
unused because its source wing cannot be recovered reliably. Canvas geometry
starts under `wt_canvas_layout_v2` with qualified keys. Attention broadcasts
use a user-scoped v2 channel and carry both IDs. `make web` includes regression
tests for equal provider IDs on two wings, independent attention/preview state,
canvas startup rekey/focus/removal, and stale terminal connection references.
These tests verify UI state isolation; supported-browser launch/reconnect QA
still requires the Browser runtime's Node REPL tool.

Preview input conflicts preserve the agent session and expose explicit
`Take control`; `Observe` appears only when the wing already enables spectate.
The UI never repeats takeover during reconnect. Resize requests carry the
acknowledged `controller_id`, including canvas panes; a pending, replaced or
read-only attachment cannot send resize. Canvas Stop retains the card until
the wing returns its typed acknowledgement and leaves a readable error after
failure. Temporary launch IDs cannot be stopped before `pty.started`.
Frontend tests exercise the exact wire flags, controller binding, action
buttons and deferred/rejected stop acknowledgements. They do not replace
live browser-to-egg acceptance against the preview adapter.
