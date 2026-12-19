package docscheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/ehrlich-b/wingthing/internal/testsocket"
)

var markdownLink = regexp.MustCompile(`\[[^]]+\]\(([^)\s]+)`) // local links in current docs use no spaces

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLocalMarkdownLinksResolve(t *testing.T) {
	broken, err := brokenLocalMarkdownLinks(repositoryRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range broken {
		t.Error(link)
	}
}

func brokenLocalMarkdownLinks(root string) ([]string, error) {
	var broken []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// Checkout-local caches and live fixture state are not repository docs.
			if path == filepath.Join(root, ".scratch") {
				return filepath.SkipDir
			}
			if entry.Name() == ".git" || entry.Name() == "node_modules" || entry.Name() == "dist" || entry.Name() == "out" || entry.Name() == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, match := range markdownLink.FindAllSubmatch(data, -1) {
			target := string(match[1])
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
				strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "#") ||
				strings.HasPrefix(target, "/") {
				continue
			}
			if i := strings.IndexByte(target, '#'); i >= 0 {
				target = target[:i]
			}
			if target == "" {
				continue
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), filepath.FromSlash(target)))
			if _, statErr := os.Stat(resolved); statErr != nil {
				rel, _ := filepath.Rel(root, path)
				broken = append(broken, fmt.Sprintf("%s links to missing %q", rel, target))
			}
		}
		return nil
	})
	return broken, err
}

func TestLocalMarkdownLinksIgnoreGeneratedDirectories(t *testing.T) {
	root := testsocket.Dir(t)
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{".git", "node_modules", "dist", "out", "build", "mobile/android/app/build/intermediates", ".scratch"} {
		write(dir+"/NOTICE.md", "[upstream license](missing-license.md)")
	}
	write("docs/README.md", "[project](../README.md)")
	write("README.md", "Project documentation")
	broken, err := brokenLocalMarkdownLinks(root)
	if err != nil || len(broken) != 0 {
		t.Fatalf("generated directories must be ignored: broken=%v, err=%v", broken, err)
	}
	write("docs/broken.md", "[missing](missing.md)")
	broken, err = brokenLocalMarkdownLinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("docs", "broken.md") + ` links to missing "missing.md"`
	if len(broken) != 1 || broken[0] != want {
		t.Fatalf("repository docs must still be checked: got %v, want [%s]", broken, want)
	}
}

func TestPublicDocumentationContractsStayAligned(t *testing.T) {
	root := repositoryRoot(t)
	publicFiles := []string{
		"README.md",
		"docs/release-notes/v0.150.0.md",
		"SKILL.md",
		"docs/fly-ops.md",
		"docs/agent-manager-product-brief.md",
		"docs/testing.md",
		"docs/preview-channel.md",
		"docs/preview-provider-onboarding.md",
		"docs/ssh-remote-sessions.md",
		"docs/security.md",
		"docs/skills/create-egg/SKILL.md",
		"web/index.html",
		"internal/relay/templates/base.html",
		"internal/relay/templates/home.html",
		"internal/relay/templates/docs.html",
		"internal/relay/templates/patterns.html",
		"internal/relay/templates/privacy.html",
		"internal/relay/templates/terms.html",
		"internal/relay/templates/install.html",
	}
	err := filepath.WalkDir(filepath.Join(root, "patterns"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".md") {
			rel, _ := filepath.Rel(root, path)
			publicFiles = append(publicFiles, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range publicFiles {
		data, readErr := os.ReadFile(filepath.Join(root, rel))
		if readErr != nil {
			t.Fatal(readErr)
		}
		lower := strings.ToLower(string(data))
		for _, banned := range []string{"grandfather", "state = client-side", "workflows people are asking for"} {
			if strings.Contains(lower, banned) {
				t.Errorf("public documentation %s contains internal implementation/migration wording %q", rel, banned)
			}
		}
	}

	mustContain := map[string][]string{
		"README.md": {"WT_ROOST_ALLOWED_EMAILS", "never silently falls back", "first log\nin and start Wingthing on every execution machine"},
		"SKILL.md":  {"every execution machine must run `wt login` and `wt start`", "both account-level hosted-relay access", "does not require a wingthing.ai hosted-relay entitlement"},
		"patterns/shared-web-roost/INSTRUCTIONS.md":    {"WT_ROOST_ALLOWED_EMAILS", "OAuth by itself proves"},
		"patterns/hosted-browser-wing/INSTRUCTIONS.md": {"Account access and wing policy are independent", "wt login", "wt start", "self-hosted roost", "application-encrypted"},
		"internal/relay/templates/base.html":           {`href="/install" class="nav-cta">Install wingthing`, `href="/login">Log in`, ">Open app</a>"},
		"internal/relay/templates/home.html":           {"The agent manager for agents <span>(and people)</span>", "Wingthing is an open-source (MIT) tool", "How a wing owns the work", `href="/patterns">choose a route</a>`},
		"internal/relay/templates/docs.html":           {"WT_BASE_URL=https://roost.example.com", "WT_ROOST_ALLOWED_EMAILS", "wt roost start --addr :8080", "wt serve --addr :8080", "never silently changes", "gateway database contains", "does not let an account grant itself relay access", "no request happens until you choose load or open", "200,000 serialized terminal characters", "a wing binary from before", "stop or isolate the wing", "Remote execution through direct MCP or the hosted browser needs a running wing", "Local stdio MCP needs an independently running wing", "a self-hosted roost embeds its own wing and needs no separate wing daemon", "connector token", "wt login", "wt start"},
		"internal/relay/templates/patterns.html":       {"/patterns/hosted-browser-wing/INSTRUCTIONS.md", "account with hosted-relay access", "hosted browser -> encrypted relay -> selected wing", "authorization for the connector account", "parent/connector needs"},
		"internal/relay/templates/privacy.html":        {"gateway database contains", "embedded wing separately keeps", "200,000 serialized terminal characters", "Clearing the site's browser data removes"},
		"fly.toml":                                     {`WT_RELAY_POLICY = "direct-free"`, "WT_RELAY_MIGRATION_BEFORE"},
		"docs/security.md":                             {"not a downgrade-compatible security policy", "stop the wing or isolate it"},
		"docs/fly-ops.md":                              {"GitLab release checklist", "it does not", "publish a GitLab release", "not a completed security boundary until every", "active `fly.toml` is deliberately login-only", "Two edits", `processes = ["login", "edge"]`, "does not exercise a mixed Fly login/edge fleet"},
	}
	for rel, phrases := range mustContain {
		data, readErr := os.ReadFile(filepath.Join(root, rel))
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, phrase := range phrases {
			if !strings.Contains(string(data), phrase) {
				t.Errorf("%s must contain %q", rel, phrase)
			}
		}
	}

	terms, err := os.ReadFile(filepath.Join(root, "internal/relay/templates/terms.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(terms)), "sandbox is permissive by default") {
		t.Fatal("public terms contradict the restrictive default sandbox policy")
	}
	index, err := os.ReadFile(filepath.Join(root, "web/index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(index), "Hosted relay fallback") {
		t.Fatal("hosted app implies a native relay fallback that is not implemented")
	}
	if strings.Count(string(index), `referrerpolicy="no-referrer"`) != 2 {
		t.Fatal("preview iframe and open link must both suppress referrers")
	}
	docs, err := os.ReadFile(filepath.Join(root, "internal/relay/templates/docs.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(docs)), "sqlite database contains only auth state") {
		t.Fatal("public docs omit gateway metadata and the embedded wing's local durable state")
	}
	if strings.Contains(string(docs), "the only place it can send them is the agent's own API") {
		t.Fatal("public docs overstate credential protection when operators can broaden the network allowlist")
	}
	install, err := os.ReadFile(filepath.Join(root, "internal/relay/templates/install.html"))
	if err != nil {
		t.Fatal(err)
	}
	installText := string(install)
	for _, phrase := range []string{"wt roost start --https", "wt mcp connect", "connector token", "authorized for the connector account", "hosted browser terminal and control relay require relay access", "certutil"} {
		if !strings.Contains(installText, phrase) {
			t.Errorf("public install flow must contain %q", phrase)
		}
	}
	if strings.Contains(strings.ToLower(installText), "single binary, no dependencies") {
		t.Fatal("public install flow hides optional HTTPS and agent CLI dependencies")
	}
}

func TestPublicHomeExplainsMechanicsBeforeSetupAndIllustration(t *testing.T) {
	root := repositoryRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "internal/relay/templates/home.html"))
	if err != nil {
		t.Fatal(err)
	}
	home := string(data)
	previous := -1
	for _, marker := range []string{`class="tagline"`, `class="how"`, `class="home-setup"`, `class="product-preview"`} {
		index := strings.Index(home, marker)
		if index < 0 || index <= previous {
			t.Fatalf("homepage must explain the tool and wing before setup and illustration: %s", marker)
		}
		previous = index
	}
	for _, required := range []string{`Illustrative example`, `aria-label="Illustrative work"`, `browser access uses a self-hosted roost or an entitled hosted account`, `Headless run results stay in the CLI and MCP`} {
		if !strings.Contains(home, required) {
			t.Errorf("homepage preview is missing %q", required)
		}
	}
	if strings.Contains(home, "hero.mp4") || strings.Contains(home, "autoplay") {
		t.Fatal("homepage must not include the removed recording or automatic playback")
	}
	if strings.Contains(home, `data-route=`) {
		t.Fatal("homepage must not contain the detailed data-route map")
	}
}

func TestPublicEntryPointsKeepLocalAgentFirstHierarchy(t *testing.T) {
	root := repositoryRoot(t)
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	ordered := map[string][]string{
		"README.md": {
			"## 1. Local agent control: stdio MCP",
			"## 2. Local human terminal: sandboxed agent",
			"## 3. Different machines: direct remote MCP",
			"## 4. Browser visibility: self-hosted roost",
			"## 5. Hosted browser relay: entitled and optional",
		},
		"SKILL.md": {
			"1. **Local agent control:**",
			"2. **Local human terminal:**",
			"3. **Direct remote MCP:**",
			"4. **Self-hosted browser:**",
			"5. **Optional hosted browser:**",
		},
		"patterns/SKILL.md": {
			"1. **Local agent control with stdio MCP:**",
			"2. **Local sandboxed agent terminal for a person:**",
			"3. **Direct remote MCP when machines differ:**",
			"4. **Self-hosted roost when a person needs a browser:**",
			"5. **Optional entitled hosted relay:**",
		},
	}
	for _, rel := range []string{
		"internal/relay/templates/docs.html",
		"internal/relay/templates/install.html",
		"internal/relay/templates/patterns.html",
	} {
		first, second := `data-route="local-human"`, `data-route="local-agent"`
		ordered[rel] = []string{
			first,
			second,
			`data-route="direct-remote"`,
			`data-route="self-hosted-browser"`,
			`data-route="hosted-relay"`,
		}
	}

	for rel, markers := range ordered {
		text := read(rel)
		previous := -1
		for _, marker := range markers {
			index := strings.Index(text, marker)
			if index < 0 {
				t.Errorf("%s is missing hierarchy marker %q", rel, marker)
				continue
			}
			if index <= previous {
				t.Errorf("%s places %q out of its entry-point order", rel, marker)
			}
			previous = index
		}
	}

	contracts := map[string][]string{
		"README.md": {
			"using the code and provider login already\nthere",
			"No Wingthing account is required",
			"Native `wt attach` can attach to a standalone egg", "no `WT_MCP_CLIENT` principal is named", "expected wing identity is pinned", "checks grants and session ownership", "An authorization denial or a lost attachment never triggers that fallback",
			"It never silently falls back to the hosted relay",
			"run the browser portal locally first",
			"already has hosted-relay access",
		},
		"internal/relay/templates/docs.html": {
			"existing project directories and the current OS user's existing provider logins",
			"connector token",
			"Run <code>wt start</code> on the parent only when that machine also executes agents",
			"The connector never silently changes to hosted relay",
			"Remote execution through direct MCP or the hosted browser needs a running wing",
			"Local stdio MCP needs an independently running wing", "a self-hosted roost embeds its own wing and needs no separate wing daemon",
			"This self-hosted route needs no Wingthing account or hosted-relay entitlement",
			"requires an account with hosted-relay access",
		},
		"internal/relay/templates/install.html": {
			"Child agents use the existing code and provider login on this computer",
			"authorized for the connector account",
			"parent/connector machine",
			"connector token",
			"Run <code>wt start</code> on the parent only when that machine also executes agents",
			"never silently fall back to hosted relay",
			"No Wingthing account or hosted-relay entitlement is required",
			"hosted browser terminal and control relay require relay access",
		},
		"internal/relay/templates/patterns.html": {
			"parent AI -> local stdio MCP -> local child agents",
			"person -> local sandboxed agent terminal -> reattach later",
			"parent AI -> direct remote MCP -> selected wing -> agent",
			"authorization for the connector account (personal or organization)",
			"The parent/connector needs:",
			"localhost browser -> local portal -> SSH tunnel -> remote wing -> agent",
			"hosted browser -> encrypted relay -> selected wing -> agent",
		},
	}
	for rel, phrases := range contracts {
		text := read(rel)
		for _, phrase := range phrases {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s must preserve hierarchy contract %q", rel, phrase)
			}
		}
	}
}

func TestUsageRecipesPointToTheCorrectRoute(t *testing.T) {
	root := repositoryRoot(t)
	contracts := map[string][]string{
		"patterns/local-subagents/INSTRUCTIONS.md": {
			"Start here",
			"Local stdio MCP uses the code and provider logins already on\nthis machine",
			"no Wingthing account, roost, or hosted relay", "independently running local wing",
		},
		"patterns/local-sandbox/INSTRUCTIONS.md": {
			"when a person wants a local sandboxed",
			"local stdio MCP setup",
		},
		"patterns/remote-orchestration/INSTRUCTIONS.md": {
			"only when the parent agent and execution wing are on different",
			"prefer\nlocal `wt mcp stdio`",
			"does not proxy direct MCP payloads or silently switch",
		},
		"patterns/personal-remote-wing/INSTRUCTIONS.md": {
			"when a person needs browser visibility",
			"the first browser route to consider",
			"does not use wingthing.ai or require a hosted-relay entitlement",
		},
		"patterns/hosted-browser-wing/INSTRUCTIONS.md": {
			"Use this optional route only",
			"Prefer\na self-hosted roost",
			"already has hosted-relay access",
		},
	}
	for rel, phrases := range contracts {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, phrase := range phrases {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s must preserve route contract %q", rel, phrase)
			}
		}
	}
}

func TestRemoteOrchestrationParentUsesAuthorizedAccount(t *testing.T) {
	root := repositoryRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "patterns/remote-orchestration/INSTRUCTIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	start := strings.Index(text, "## 2. Connect the parent AI")
	end := strings.Index(text, "## 3. Use it")
	if start < 0 || end <= start {
		t.Fatal("remote orchestration recipe must preserve the parent connector section")
	}
	parentSection := text[start:end]
	for _, phrase := range []string{
		"account authorized for the execution wings",
		"personally or\nthrough organization membership",
	} {
		if !strings.Contains(parentSection, phrase) {
			t.Errorf("parent connector instructions must contain %q", phrase)
		}
	}
	if strings.Contains(parentSection, "same account") {
		t.Error("parent connector instructions must not require the same account")
	}
}

func TestFlyOperationsDocumentationMatchesActiveConfiguration(t *testing.T) {
	root := repositoryRoot(t)
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	fly := read("fly.toml")
	if !regexp.MustCompile(`(?m)^\s*login\s*=`).MatchString(fly) {
		t.Fatal("fly.toml must define the active login process")
	}
	if regexp.MustCompile(`(?m)^\s*edge\s*=`).MatchString(fly) {
		t.Fatal("the checked-in Fly contract expects the optional edge process to remain disabled")
	}

	httpStart := strings.Index(fly, "[http_service]")
	if httpStart < 0 {
		t.Fatal("fly.toml has no http_service section")
	}
	httpEnd := strings.Index(fly[httpStart+1:], "\n[")
	if httpEnd < 0 {
		httpEnd = len(fly) - httpStart - 1
	}
	httpService := fly[httpStart : httpStart+1+httpEnd]
	if !strings.Contains(httpService, `processes = ["login"]`) || strings.Contains(httpService, `"edge"`) {
		t.Fatalf("checked-in http_service must route only to login:\n%s", httpService)
	}
	for _, phrase := range []string{
		`processes = ["login"]`,
		`processes = ["login", "edge"]`,
		"ordinary `fly deploy` of the checked-in file does not create or route",
		"before creating edge machines",
	} {
		if !strings.Contains(read("docs/fly-ops.md"), phrase) {
			t.Errorf("docs/fly-ops.md must contain %q", phrase)
		}
	}

	makefile := read("Makefile")
	for _, phrase := range []string{"edge process is disabled in fly.toml", "edge is not attached to http_service.processes"} {
		if !strings.Contains(makefile, phrase) {
			t.Errorf("deploy-edge must guard the inactive Fly topology with %q", phrase)
		}
	}

	serve := read("internal/localrelay/serve.go")
	detect := strings.Index(serve, `if runtime.FlyMachineID != "" && runtime.NodeRole == ""`)
	load := strings.Index(serve, "cfg, err := config.Load()")
	if detect < 0 || load < 0 || detect > load {
		t.Fatal("Fly role detection must remain before config.Load so config initialization cannot fabricate /data")
	}
}

func TestCompatibilityDocumentationNamesTheConfiguredBaseline(t *testing.T) {
	root := repositoryRoot(t)
	checks := []struct {
		path        string
		mustHave    []string
		mustNotHave []string
	}{
		{path: "Makefile", mustHave: []string{"configured historical", "v0.144.1", "v0.147.0", "WT_COMPAT_BASELINE_REF"}, mustNotHave: []string{"against the last published"}},
		{path: "docs/fly-ops.md", mustHave: []string{"configured historical-baseline", "v0.144.1", "v0.147.0", "WT_COMPAT_BASELINE_REF"}, mustNotHave: []string{"real N-1/current"}},
		{path: "docs/testing.md", mustHave: []string{"configured-baseline and candidate", "v0.144.1", "v0.147.0", "WT_COMPAT_BASELINE_REF"}, mustNotHave: []string{"real last-release", "live N-1/N gateway-wing"}},
	}
	for _, check := range checks {
		data, err := os.ReadFile(filepath.Join(root, check.path))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, phrase := range check.mustHave {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s must name %q", check.path, phrase)
			}
		}
		for _, stale := range check.mustNotHave {
			if strings.Contains(text, stale) {
				t.Errorf("%s overstates the pinned compatibility gate with %q", check.path, stale)
			}
		}
	}

	script, err := os.ReadFile(filepath.Join(root, "scripts/test-backward-compat.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, phrase := range []string{
		`if [ -z "${WT_COMPAT_BASELINE_REF:-}" ]; then`,
		`for baseline_ref in v0.144.1 v0.147.0 v0.149.5; do`,
		`WT_COMPAT_BASELINE_REF="$baseline_ref" "$0"`,
		`BASELINE_REF="$WT_COMPAT_BASELINE_REF"`,
	} {
		if !strings.Contains(string(script), phrase) {
			t.Errorf("compatibility script must keep the default baselines and an explicit override: missing %q", phrase)
		}
	}
}

func TestCurrentDesignDocsDoNotHardCodeMCPToolCounts(t *testing.T) {
	root := repositoryRoot(t)
	// Tool membership is a tested contract in internal/control. Numeric prose
	// counts drift without explaining which adapter or version they describe.
	countClaim := regexp.MustCompile(`(?i)(?:all\s+)?\d+\s+(?:local\s+)?(?:mcp\s+)?tool(?:s|\s+schemas)\b`)
	for _, rel := range []string{
		"docs/agent-manager-product-brief.md",
		"docs/security.md",
		"docs/fly-ops.md",
		"docs/preview-channel.md",
		"docs/preview-provider-onboarding.md",
		"docs/ssh-remote-sessions.md",
		"docs/testing.md",
	} {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if claim := countClaim.Find(data); claim != nil {
			t.Errorf("%s hard-codes an MCP tool count %q; name the registry-defined operation set instead", rel, claim)
		}
	}
}

// These checks name current boundaries and protocol terms in living references.
// Line wrapping and the wording of historical receipts are not contracts.
func checkDocumentationBoundary(t *testing.T, path string, required, stale []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot(t), path))
	if err != nil {
		t.Fatal(err)
	}
	normalize := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	text := normalize(string(data))
	for _, phrase := range required {
		if !strings.Contains(text, normalize(phrase)) {
			t.Errorf("%s must document %q", path, phrase)
		}
	}
	for _, phrase := range stale {
		if strings.Contains(text, normalize(phrase)) {
			t.Errorf("%s contains stale boundary claim %q", path, phrase)
		}
	}
}

func TestSandboxDocumentationMatchesImplementedBoundary(t *testing.T) {
	checkDocumentationBoundary(t, "docs/skills/create-egg/SKILL.md", []string{
		"HOME write isolation", "not a filesystem allowlist", "locations outside HOME",
		"one uniform raw-networking mode", "route-less namespace", "no Seatbelt network deny",
	}, []string{"root filesystem read-only", "read-only root mount", "Unrestricted network defeats"})

	checkDocumentationBoundary(t, "docs/security.md", []string{
		"HOME write isolation", "not a filesystem allowlist",
		"fresh mount namespace starts with a cloned view", "locations outside HOME",
		"broadest platform policy", "any CONNECT destination", "route-less namespace",
		"macOS emits no Seatbelt network deny", "`domain:port` and `*:port` are not accepted policy forms",
		"filesystem-denial and Unix-socket", "`network-outbound` rules",
		"overlapping mandatory deny still wins", "listing only `localhost` does not forward every host",
	}, []string{"root filesystem read-only", "inherits the parent's mount namespace", `"*" in any layer = full network`})
}

func TestCurrentArchitectureDocumentsShippedAndDeferredBoundaries(t *testing.T) {
	checkDocumentationBoundary(t, "docs/agent-manager-product-brief.md", []string{
		"VTerm snapshots and bounded scrollback by default",
		"Free native MCP is separate", "Browser-direct terminal transport has not shipped",
		"not an automatic fallback claim", "never changes to the hosted relay",
		"`conversation_checkpoint`", "native text receipt", "causality unverified",
		"home identity and owner epoch stay unimplemented",
	}, []string{"Today, all bytes flow through the roost", "The roost transits all traffic today"})
	checkDocumentationBoundary(t, "docs/security.md", []string{
		"`wt mcp stdio --unsandboxed`", "`outer-boundary`",
		"no nested filesystem, network, syscall or resource restriction",
		"A free account uses `wt mcp connect`", "an account with hosted-relay access",
	}, nil)
	checkDocumentationBoundary(t, "docs/testing.md", []string{
		"A fake protocol pass does not establish authenticated provider acceptance",
		"Native Codex parser/journal fixtures do not establish live supervisor readiness",
	}, nil)
}

func TestReleaseVerifiesArtifactsFromBothGitLabGates(t *testing.T) {
	root := repositoryRoot(t)
	data, err := os.ReadFile(filepath.Join(root, ".gitlab-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	type job struct {
		Stage  string
		Script []string
		Needs  []struct {
			Job       string
			Artifacts bool
		}
		Artifacts struct{ Paths []string }
	}
	var pipeline struct {
		Deterministic job `yaml:"deterministic"`
		MacOS         job `yaml:"macos-sandbox"`
		Package       job `yaml:"verify-release"`
	}
	if err := yaml.Unmarshal(data, &pipeline); err != nil {
		t.Fatal(err)
	}
	linux := pipeline.Deterministic
	if linux.Stage != "verify" || len(linux.Script) != 2 ||
		!strings.Contains(linux.Script[0], "release-verify.py gate linux") ||
		!strings.Contains(linux.Script[1], `make release CHANNEL=stable VERSION="$CI_COMMIT_TAG"`) {
		t.Fatal("Linux must build once after the release gates, using the tag version")
	}
	if pipeline.MacOS.Stage != "verify" || len(pipeline.MacOS.Script) != 1 ||
		!strings.Contains(pipeline.MacOS.Script[0], "release-verify.py gate macos") {
		t.Fatal("native macOS gate must run in the verification stage")
	}
	needs := map[string]bool{}
	for _, dependency := range pipeline.Package.Needs {
		needs[dependency.Job] = dependency.Artifacts
	}
	if len(needs) != 2 || !needs["deterministic"] || !needs["macos-sandbox"] {
		t.Fatal("packaging must download artifacts from both mandatory release gates")
	}
	for _, expected := range []struct {
		job  job
		path string
	}{{linux, "dist/"}, {linux, "release-gates/"}, {pipeline.MacOS, "release-gates/"}, {pipeline.Package, "verified-release/"}} {
		if !strings.Contains("\n"+strings.Join(expected.job.Artifacts.Paths, "\n")+"\n", "\n"+expected.path+"\n") {
			t.Errorf("missing retained release artifact path %q", expected.path)
		}
	}
	if pipeline.Package.Stage != "package" || len(pipeline.Package.Script) != 1 ||
		!strings.Contains(pipeline.Package.Script[0], "release-verify.py package") ||
		strings.Contains(pipeline.Package.Script[0], "--dry-run") {
		t.Fatal("release packaging must validate the gated artifacts with release profiles")
	}
	if count := strings.Count(string(data), "make release"); count != 1 {
		t.Fatalf("release workflow builds artifacts %d times, want exactly once in the gated job", count)
	}
	if regexp.MustCompile(`(?m)^\s*release:`).Match(data) {
		t.Error("verification workflow must not define a release publisher")
	}
	for _, banned := range []string{"gh release", "GH_TOKEN", "fly deploy"} {
		if strings.Contains(string(data), banned) {
			t.Errorf("verification workflow must not publish or deploy: %q", banned)
		}
	}
}

func TestContainerDefaultPreservesStateAndLocalBoundary(t *testing.T) {
	root := repositoryRoot(t)
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	image := string(dockerfile)
	for _, phrase := range []string{"ENV HOME=/data", "umask 077", "exec ./wt serve"} {
		if !strings.Contains(image, phrase) {
			t.Errorf("Dockerfile must contain %q", phrase)
		}
	}
	if strings.Contains(image, "exec ./wt serve --addr :8080") {
		t.Fatal("standalone image bypasses wt serve's implicit loopback-only local listener")
	}

	docs, err := os.ReadFile(filepath.Join(root, "internal/relay/templates/docs.html"))
	if err != nil {
		t.Fatal(err)
	}
	public := string(docs)
	for _, phrase := range []string{
		"docker run --network host -v wt-data:/data wingthing",
		"The image runs the gateway only",
		"Do not publish a no-login container",
	} {
		if !strings.Contains(public, phrase) {
			t.Errorf("container documentation must contain %q", phrase)
		}
	}
}
