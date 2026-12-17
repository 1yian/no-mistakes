//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/eval"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// The opt-in review.max_fix_rounds budget (issue #683), driven through the
// real binary, daemon, and `axi` CLI against a fake reviewer that keeps
// reporting a finding after every fix. The oracle is the documented contract
// in docs reference/repo-config.md#reviewmax_fix_rounds: automatic and
// explicit fixes share one budget, the exhausted gate parks with the remaining
// findings plus a review-fix-rounds-exhausted notice, further fixes are
// refused with fix_rounds_exhausted, --yes stands aside, the value is
// trusted-default-branch-only and pinned per run, 0/unset is unlimited, and
// negative or non-integer values fail configuration loading.

const fixRoundLimitFixerMarker = "Investigate previous review findings"

// fixRoundLimitScenario returns a fake-agent scenario. The initial review
// reports one finding; every fixer turn appends a line to service.txt (so
// each fix commits a real change); every rereview either still reports a
// finding (persistent) or comes back clean.
func fixRoundLimitScenario(t *testing.T, persistent bool) string {
	t.Helper()
	rereview := "[]"
	if persistent {
		rereview = `
        - id: still-broken
          severity: warning
          file: service.txt
          description: "Service is still broken after the fix"
          action: auto-fix`
	}
	body := fmt.Sprintf(`actions:
  - match: "Fix-round provenance:"
    structured:
      findings: %s
      summary: "rereview"
      risk_level: low
      risk_rationale: "rereviewed"
      risk_scope: source-or-external
  - match: %q
    edits:
      - path: service.txt
        old: "end\n"
        new: "fixed\nend\n"
    structured:
      findings: []
      summary: "fix applied"
  - match: "Review the code changes and return structured findings"
    structured:
      findings:
        - id: broken-service
          severity: warning
          file: service.txt
          description: "Service is broken"
          action: auto-fix
      summary: "one finding"
      risk_level: medium
      risk_rationale: "broken service"
      risk_scope: source-or-external
  - structured:
      findings: []
      summary: "clean"
      risk_level: low
      risk_rationale: "none"
      risk_scope: source-or-external
      tested: ["fixture"]
      testing_summary: "fixture"
      scenarios:
        - name: "fixture"
          result: pass
          live: true
          evidence: "fixture"
          reason: ""
      verdict: go
      artifacts: []
      title: "fix: service"
      body: "Service fixed"
`, rereview, fixRoundLimitFixerMarker)
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newFixRoundLimitHarness commits trustedConfig to the default branch (the
// only source review.max_fix_rounds is read from), pushes it, and inits.
func newFixRoundLimitHarness(t *testing.T, persistent bool, trustedConfig string) *Harness {
	t.Helper()
	h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: fixRoundLimitScenario(t, persistent)})
	if trustedConfig != "" {
		h.setTrustedConfig(trustedConfig, "trusted review budget")
	}
	if out, err := h.Run("init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	return h
}

func (h *Harness) setTrustedConfig(content, message string) {
	h.t.Helper()
	h.CommitChange("main", ".no-mistakes.yaml", content, message)
	if out, err := h.runGit(context.Background(), h.WorkDir, "push", "origin", "main"); err != nil {
		h.t.Fatalf("push trusted repo config: %v\n%s", err, out)
	}
}

func (h *Harness) fixerTurns() int {
	n := 0
	for _, inv := range h.AgentInvocations() {
		if strings.Contains(inv.Prompt, fixRoundLimitFixerMarker) {
			n++
		}
	}
	return n
}

func (h *Harness) startFeature(branch string) {
	h.t.Helper()
	h.CommitChange(branch, "service.txt", "broken service\nend\n", "service")
}

func axiStatus(t *testing.T, h *Harness) string {
	t.Helper()
	out, err := h.Run("axi", "status")
	if err != nil {
		t.Fatalf("axi status: %v\n%s", err, out)
	}
	return out
}

func reviewFindingIDs(t *testing.T, h *Harness, branch string) []string {
	t.Helper()
	run := h.ActiveRun(branch)
	if run == nil {
		t.Fatalf("no active run for %s", branch)
	}
	step, ok := findStep(run.Steps, types.StepReview)
	if !ok || step.FindingsJSON == nil {
		t.Fatalf("review step has no findings: %+v", step)
	}
	findings, err := types.ParseFindingsJSON(*step.FindingsJSON)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range findings.Items {
		if f.ID == "review-fix-rounds-exhausted" {
			continue
		}
		ids = append(ids, f.ID)
	}
	return ids
}

func TestReviewFixRoundLimit_ExplicitFixExhaustsAndPinsTheBudget(t *testing.T) {
	h := newFixRoundLimitHarness(t, true, "review:\n  max_fix_rounds: 1\n")
	branch := "feature/round-limit-explicit"
	h.startFeature(branch)

	initial, err := h.Run("axi", "run", "--intent", "Fix the broken service")
	if err != nil || !strings.Contains(initial, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, initial)
	}
	if strings.Contains(initial, "review-fix-rounds-exhausted") {
		t.Fatalf("the initial review spent a fix round:\n%s", initial)
	}
	t.Logf("EVIDENCE initial park (no fix spent yet):\n%s", initial)

	fixed, err := h.Run("axi", "respond", "--action", "fix", "--findings", "broken-service")
	if err != nil {
		t.Fatalf("first explicit fix: %v\n%s", err, fixed)
	}
	waitForStepStatus(t, h, branch, types.StepReview, types.StepStatusFixReview, 90*time.Second)
	parked := axiStatus(t, h)
	for _, want := range []string{"review-fix-rounds-exhausted", "1/1", "Service is still broken after the fix", "budget is exhausted"} {
		if !strings.Contains(parked+fixed, want) {
			t.Fatalf("exhausted park is missing %q:\nrespond:\n%s\nstatus:\n%s", want, fixed, parked)
		}
	}
	t.Logf("EVIDENCE exhausted park after 1/1 explicit fix:\nrespond:\n%s\nstatus:\n%s", fixed, parked)
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("fixer turns = %d, want 1", got)
	}

	// Raising the trusted limit mid-run must not extend this run's budget.
	h.setTrustedConfig("review:\n  max_fix_rounds: 5\n", "raise budget mid-run")
	h.Checkout(branch)

	ids := reviewFindingIDs(t, h, branch)
	refused, err := h.Run("axi", "respond", "--action", "fix", "--findings", strings.Join(ids, ","))
	if err == nil && !strings.Contains(refused, "fix_rounds_exhausted") {
		t.Fatalf("second fix was not refused:\n%s", refused)
	}
	if !strings.Contains(refused, "fix_rounds_exhausted") {
		t.Fatalf("refusal does not name fix_rounds_exhausted: %v\n%s", err, refused)
	}
	t.Logf("EVIDENCE second fix refused (config raised to 5 mid-run): err=%v\n%s", err, refused)
	time.Sleep(2 * time.Second)
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("a refused fix still ran the fixer: turns = %d", got)
	}
	run := h.ActiveRun(branch)
	if step, _ := findStep(run.Steps, types.StepReview); step.Status != types.StepStatusFixReview {
		t.Fatalf("refused fix released the gate: review status = %s", step.Status)
	}

	approved, err := h.Run("axi", "respond", "--action", "approve")
	if err != nil {
		t.Fatalf("explicit approve: %v\n%s", err, approved)
	}
	final := h.WaitForRun(branch, 120*time.Second)
	if final.Status != types.RunCompleted {
		t.Fatalf("run after explicit approve = %s (error=%s)", final.Status, deref(final.Error))
	}
	t.Logf("EVIDENCE explicit approve completes the run: status=%s\n%s", final.Status, approved)
}

func explicitFixAll(t *testing.T, h *Harness, branch string) string {
	t.Helper()
	ids := reviewFindingIDs(t, h, branch)
	out, err := h.Run("axi", "respond", "--action", "fix", "--findings", strings.Join(ids, ","))
	if err != nil {
		t.Fatalf("explicit fix %v: %v\n%s", ids, err, out)
	}
	waitForStepStatus(t, h, branch, types.StepReview, types.StepStatusFixReview, 90*time.Second)
	return out
}

// An automatic fix alone can exhaust the budget (it caps auto_fix.review),
// and `axi run --yes` - which would otherwise approve a fix_review gate -
// stands aside on the exhausted gate instead of approving it.
func TestReviewFixRoundLimit_AutomaticFixExhaustsAndYesStandsAside(t *testing.T) {
	h := newFixRoundLimitHarness(t, true, "auto_fix:\n  review: 3\nreview:\n  max_fix_rounds: 1\n")
	branch := "feature/round-limit-yes"
	h.startFeature(branch)

	out, err := h.Run("axi", "run", "--yes", "--intent", "Fix the broken service")
	t.Logf("EVIDENCE axi run --yes with auto_fix.review=3, max_fix_rounds=1: err=%v\n%s", err, out)
	if !strings.Contains(out, "total fix-round budget exhausted; --yes leaves the remaining findings awaiting an explicit response") {
		t.Fatalf("--yes did not stand aside on the exhausted gate:\n%s", out)
	}
	if !strings.Contains(out, "1/1") {
		t.Fatalf("exhausted notice does not report 1/1 fix rounds:\n%s", out)
	}
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("fixer turns = %d, want 1 (auto_fix.review=3 capped by max_fix_rounds=1)", got)
	}
	run := h.ActiveRun(branch)
	if run == nil {
		t.Fatal("run ended instead of parking")
	}
	if step, _ := findStep(run.Steps, types.StepReview); step.Status != types.StepStatusFixReview {
		t.Fatalf("review not parked after --yes: %s", step.Status)
	}
}

// Automatic and explicit fixes spend one shared budget: auto_fix.review=1
// plus one explicit fix exhausts max_fix_rounds=2.
func TestReviewFixRoundLimit_AutomaticAndExplicitShareTheBudget(t *testing.T) {
	h := newFixRoundLimitHarness(t, true, "auto_fix:\n  review: 1\nreview:\n  max_fix_rounds: 2\n")
	branch := "feature/round-limit-shared"
	h.startFeature(branch)

	first, err := h.Run("axi", "run", "--intent", "Fix the broken service")
	if err != nil {
		t.Fatalf("axi run: %v\n%s", err, first)
	}
	waitForStepStatus(t, h, branch, types.StepReview, types.StepStatusFixReview, 90*time.Second)
	if strings.Contains(first, "review-fix-rounds-exhausted") || h.fixerTurns() != 1 {
		t.Fatalf("after the automatic fix (1/2) the budget must not be exhausted; fixer turns=%d:\n%s", h.fixerTurns(), first)
	}
	t.Logf("EVIDENCE park after automatic fix 1/2 (no exhaustion notice):\n%s", first)

	second := explicitFixAll(t, h, branch)
	status := axiStatus(t, h)
	if !strings.Contains(second+status, "review-fix-rounds-exhausted") || !strings.Contains(second+status, "2/2") {
		t.Fatalf("automatic + explicit fix did not exhaust 2/2:\nrespond:\n%s\nstatus:\n%s", second, status)
	}
	if got := h.fixerTurns(); got != 2 {
		t.Fatalf("fixer turns = %d, want 2", got)
	}
	t.Logf("EVIDENCE exhausted 2/2 after one automatic and one explicit fix:\n%s", second)

	ids := reviewFindingIDs(t, h, branch)
	refused, err := h.Run("axi", "respond", "--action", "fix", "--findings", strings.Join(ids, ","))
	if err == nil || !strings.Contains(refused, "fix_rounds_exhausted: Review used 2/2") {
		t.Fatalf("third fix not refused: err=%v\n%s", err, refused)
	}
	if got := h.fixerTurns(); got != 2 {
		t.Fatalf("refused fix ran the fixer: turns=%d", got)
	}
	t.Logf("EVIDENCE third fix refused: err=%v\n%s", err, refused)
}

// Without review.max_fix_rounds, explicit fixes stay unlimited.
func TestReviewFixRoundLimit_UnsetIsUnlimited(t *testing.T) {
	h := newFixRoundLimitHarness(t, true, "")
	branch := "feature/round-limit-unset"
	h.startFeature(branch)
	if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, out)
	}
	for i := 1; i <= 3; i++ {
		out := explicitFixAll(t, h, branch)
		if strings.Contains(out, "fix_rounds_exhausted") || strings.Contains(out, "review-fix-rounds-exhausted") {
			t.Fatalf("explicit fix %d hit a budget with the setting unset:\n%s", i, out)
		}
	}
	if got := h.fixerTurns(); got != 3 {
		t.Fatalf("fixer turns = %d, want 3", got)
	}
	status := axiStatus(t, h)
	if strings.Contains(status, "review-fix-rounds-exhausted") {
		t.Fatalf("unset budget parked as exhausted:\n%s", status)
	}
	t.Logf("EVIDENCE three explicit fixes accepted with max_fix_rounds unset; status:\n%s", status)
}

// The pushed branch cannot set the limit, even with allow_repo_commands.
func TestReviewFixRoundLimit_PushedBranchCannotSetTheLimit(t *testing.T) {
	h := newFixRoundLimitHarness(t, true, "allow_repo_commands: true\n")
	branch := "feature/round-limit-untrusted"
	h.startFeature(branch)
	h.CommitChange(branch, ".no-mistakes.yaml", "allow_repo_commands: true\nreview:\n  max_fix_rounds: 1\n", "branch tries to set a review budget")
	if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, out)
	}
	for i := 1; i <= 2; i++ {
		out := explicitFixAll(t, h, branch)
		if strings.Contains(out, "fix_rounds_exhausted") || strings.Contains(out, "review-fix-rounds-exhausted") {
			t.Fatalf("pushed-branch max_fix_rounds was honored on fix %d:\n%s", i, out)
		}
	}
	if got := h.fixerTurns(); got != 2 {
		t.Fatalf("fixer turns = %d, want 2", got)
	}
	status := axiStatus(t, h)
	if strings.Contains(status, "review-fix-rounds-exhausted") {
		t.Fatalf("pushed-branch budget parked as exhausted:\n%s", status)
	}
	t.Logf("EVIDENCE branch-only max_fix_rounds: 1 ignored; two explicit fixes accepted; status:\n%s", status)
}

// A clean, fully covered final rereview passes normally at the limit.
func TestReviewFixRoundLimit_CleanFinalRereviewPasses(t *testing.T) {
	h := newFixRoundLimitHarness(t, false, "review:\n  max_fix_rounds: 1\n")
	branch := "feature/round-limit-clean"
	h.startFeature(branch)
	if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, out)
	}
	out, err := h.Run("axi", "respond", "--action", "fix", "--findings", "broken-service")
	if err != nil {
		t.Fatalf("explicit fix: %v\n%s", err, out)
	}
	run := h.WaitForRun(branch, 120*time.Second)
	if run.Status != types.RunCompleted {
		t.Fatalf("clean final rereview did not pass: %s (error=%s)\n%s", run.Status, deref(run.Error), out)
	}
	if strings.Contains(out, "review-fix-rounds-exhausted") || strings.Contains(out, "fix_rounds_exhausted") {
		t.Fatalf("clean final rereview reported exhaustion:\n%s", out)
	}
	t.Logf("EVIDENCE 1/1 fix with clean rereview completes: status=%s\n%s", run.Status, out)
}

// Negative and non-integer values fail configuration loading.
func TestReviewFixRoundLimit_InvalidValuesFailClosed(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"negative", "-1", "review.max_fix_rounds must be non-negative"},
		{"fractional", "1.5", "review.max_fix_rounds must be a non-negative integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFixRoundLimitHarness(t, true, "review:\n  max_fix_rounds: "+tc.value+"\n")
			branch := "feature/round-limit-invalid-" + tc.name
			h.startFeature(branch)
			out, err := h.Run("axi", "run", "--intent", "Fix the broken service")
			if !strings.Contains(out, tc.want) {
				t.Fatalf("invalid max_fix_rounds %s did not fail with %q: err=%v\n%s", tc.value, tc.want, err, out)
			}
			if h.fixerTurns() != 0 || len(h.AgentInvocations()) != 0 {
				invs := h.AgentInvocations()
				t.Fatalf("an agent launched despite invalid trusted config: %d invocations", len(invs))
			}
			t.Logf("EVIDENCE max_fix_rounds: %s rejected: err=%v\n%s", tc.value, err, out)
		})
	}
}

// The TUI's yolo resolver, like --yes, leaves the exhausted gate parked
// instead of approving it (it would otherwise approve a fix_review gate).
func TestReviewFixRoundLimit_TUIYoloStandsAside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the TUI driver uses pty.fork(), which is Unix-only")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed; it drives the TUI through a pty")
	}
	driver, err := filepath.Abs(filepath.Join("testdata", "tui_yolo_driver.py"))
	if err != nil {
		t.Fatal(err)
	}
	h := newFixRoundLimitHarness(t, true, "review:\n  max_fix_rounds: 1\n")
	branch := "feature/round-limit-tui"
	h.startFeature(branch)
	if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, out)
	}
	if out := explicitFixAll(t, h, branch); !strings.Contains(out+axiStatus(t, h), "review-fix-rounds-exhausted") {
		t.Fatalf("gate not exhausted before yolo:\n%s", out)
	}
	gated := h.ActiveRun(branch)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", driver, h.NMBin, h.WorkDir, "y", "6", "8")
	cmd.Env = os.Environ()
	screen, err := cmd.Output()
	if err != nil {
		t.Fatalf("drive the TUI: %v\n%s", err, screen)
	}
	rendered := string(screen)
	if strings.Contains(rendered, "zero-sized grid") || !strings.Contains(rendered, branch) {
		t.Fatalf("the TUI never rendered the run:\n%s", rendered)
	}
	if !strings.Contains(rendered, "end yolo") {
		t.Fatalf("yolo mode never engaged in the TUI:\n%s", rendered)
	}
	frame := lastScreenFrame(rendered)
	t.Logf("EVIDENCE TUI screen after pressing yolo at the exhausted gate:\n%s", frame)
	time.Sleep(2 * time.Second)
	after := h.RunInfo(gated.ID)
	step, _ := findStep(after.Steps, types.StepReview)
	if step.Status != types.StepStatusFixReview || after.Status == types.RunCompleted {
		t.Fatalf("yolo resolved the exhausted gate: review=%s run=%s", step.Status, after.Status)
	}
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("yolo started another fix: turns=%d", got)
	}
}

// protectedFixScenario is fixRoundLimitScenario's persistent reviewer with a
// fixer that also edits a protected file, so the one allowed fix round's
// commit is refused by protected_paths.
func protectedFixScenario(t *testing.T) string {
	t.Helper()
	body := fmt.Sprintf(`actions:
  - match: "Fix-round provenance:"
    structured:
      findings:
        - id: still-broken
          severity: warning
          file: service.txt
          description: "Service is still broken after the fix"
          action: auto-fix
      summary: "rereview"
      risk_level: low
      risk_rationale: "rereviewed"
      risk_scope: source-or-external
  - match: %q
    edits:
      - path: service.txt
        old: "end\n"
        new: "fixed\nend\n"
      - path: secret.txt
        old: "token\n"
        new: "rotated-token\n"
    structured:
      findings: []
      summary: "fix applied"
  - match: "Review the code changes and return structured findings"
    structured:
      findings:
        - id: broken-service
          severity: warning
          file: service.txt
          description: "Service is broken"
          action: auto-fix
      summary: "one finding"
      risk_level: medium
      risk_rationale: "broken service"
      risk_scope: source-or-external
  - structured:
      findings: []
      summary: "clean"
      risk_level: low
      risk_rationale: "none"
      risk_scope: source-or-external
`, fixRoundLimitFixerMarker)
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// When the last allowed fix round's commit is refused by protected_paths,
// approve and fix are both refused, and each refusal and the gate help point
// only at the responses that remain (skip or abort), never at each other.
// Oracle: docs reference/repo-config.md#protected_paths ("When the refused
// commit was Review's last allowed fix round ... only skip or abort remain").
func TestReviewFixRoundLimit_ProtectedPathRefusalOnTheLastRoundOffersOnlySkipOrAbort(t *testing.T) {
	h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: protectedFixScenario(t)})
	h.CommitChange("main", "secret.txt", "token\n", "protected file")
	h.setTrustedConfig("protected_paths:\n  - \"secret.txt\"\nreview:\n  max_fix_rounds: 1\n", "trusted protected budget")
	if out, err := h.Run("init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	branch := "feature/round-limit-protected"
	h.startFeature(branch)

	if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
		t.Fatalf("initial review gate: %v\n%s", err, out)
	}
	fixed, _ := h.Run("axi", "respond", "--action", "fix", "--findings", "broken-service")

	deadline := time.Now().Add(90 * time.Second)
	var findings string
	for time.Now().Before(deadline) {
		if run := h.ActiveRun(branch); run != nil {
			if step, ok := findStep(run.Steps, types.StepReview); ok && step.FindingsJSON != nil &&
				strings.Contains(*step.FindingsJSON, "protected-path-refusal") && reviewGateParked(step.Status) {
				findings = *step.FindingsJSON
				break
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if findings == "" {
		h.dumpDebugState()
		t.Fatalf("review never parked on a protected-path refusal:\n%s", fixed)
	}
	status := axiStatus(t, h)
	t.Logf("EVIDENCE gate after the refused last fix round:\nrespond:\n%s\nstatus:\n%s", fixed, status)
	if !strings.Contains(findings, "review-fix-rounds-exhausted") {
		t.Fatalf("refused last fix round did not exhaust the budget; findings:\n%s", findings)
	}
	if !strings.Contains(status, "skip") || !strings.Contains(status, "abort") || strings.Contains(status, "--action fix` to retry") {
		t.Fatalf("gate help does not offer only skip or abort:\n%s", status)
	}

	approve, err := h.Run("axi", "respond", "--action", "approve")
	t.Logf("EVIDENCE approve on protected+exhausted gate: err=%v\n%s", err, approve)
	if err == nil || !strings.Contains(approve, "skip this step or abort the run") || strings.Contains(approve, "use fix to retry") {
		t.Fatalf("approve refusal does not point at skip/abort: err=%v\n%s", err, approve)
	}
	ids := reviewFindingIDs(t, h, branch)
	fix, err := h.Run("axi", "respond", "--action", "fix", "--findings", strings.Join(ids, ","))
	t.Logf("EVIDENCE fix on protected+exhausted gate: err=%v\n%s", err, fix)
	if err == nil || !strings.Contains(fix, "fix_rounds_exhausted") || !strings.Contains(fix, "skip this step or abort the run") || strings.Contains(fix, "explicitly approve") {
		t.Fatalf("fix refusal does not point at skip/abort: err=%v\n%s", err, fix)
	}
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("a refused response ran the fixer: turns=%d", got)
	}

	// Skip stays available: it releases the gate rather than being refused.
	// Skipping Review then fails Push closed (pipeline-steps.md: "Pre-skipping
	// or later skipping Review leaves no approval binding, so Push fails closed
	// unless Push is also skipped"), which is unchanged by the budget.
	skipped, err := h.Run("axi", "respond", "--action", "skip")
	t.Logf("EVIDENCE skip on protected+exhausted gate: err=%v\n%s", err, skipped)
	if strings.Contains(skipped, "fix_rounds_exhausted") || strings.Contains(skipped, "cannot skip") {
		t.Fatalf("skip was refused: %v\n%s", err, skipped)
	}
	final := h.WaitForRun(branch, 60*time.Second)
	if step, _ := findStep(final.Steps, types.StepReview); reviewGateParked(step.Status) || step.Status == types.StepStatusCompleted {
		t.Fatalf("skip did not release the review gate as skipped: %s", step.Status)
	}
	if !strings.Contains(deref(final.Error), "review skip prevents push") {
		t.Fatalf("skipped Review did not end through the documented push guard: %s (error=%s)", final.Status, deref(final.Error))
	}
	if got := h.fixerTurns(); got != 1 {
		t.Fatalf("skip ran the fixer: turns=%d", got)
	}
}

func bunRegistryFixture(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var payload bytes.Buffer
	gzipWriter := gzip.NewWriter(&payload)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, file := range []struct{ name, text string }{
		{"package/package.json", `{"name":"fixture-tool","version":"1.0.0"}`},
		{"package/version.txt", "fixture dependency\n"},
	} {
		if err := tarWriter.WriteHeader(&tar.Header{Name: file.name, Mode: 0644, Size: int64(len(file.text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write([]byte(file.text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	archive := payload.Bytes()
	hash := sha512.Sum512(archive)
	requests := new(atomic.Int32)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fixture-tool-1.0.0.tgz" || requests.Add(1) != 1 {
			http.Error(w, "only the initial download is available", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(registry.Close)
	return fmt.Sprintf(`{"lockfileVersion":1,"workspaces":{"":{"dependencies":{"fixture-tool":"1.0.0"}}},"packages":{"fixture-tool":["fixture-tool@1.0.0",%q,{},%q]}}`+"\n",
		registry.URL+"/fixture-tool-1.0.0.tgz", "sha512-"+base64.StdEncoding.EncodeToString(hash[:])), requests
}

func TestDeltaReviewJourney(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX gate commands")
	}
	for _, mode := range []string{"green", "fallback", "same-file", "fast-failure", "full-failure", "post-format", "mixed", "omitted", "space-coverage", "note-identity", "bun", "bun-local", "bun-failure", "extra-error", "delivery-retry"} {
		t.Run(mode, func(t *testing.T) {
			agent := fixRoundLimitScenario(t, true)
			raw, err := os.ReadFile(agent)
			if err != nil {
				t.Fatal(err)
			}
			file := "other.txt"
			if mode == "same-file" {
				file = "service.txt"
			}
			scenario := strings.Replace(string(raw), "file: service.txt", "file: "+file, 1)
			scenario = strings.Replace(scenario, "id: still-broken", "id: broken-service", 1)
			scenario = strings.Replace(scenario, "Service is still broken after the fix", "Check the fallback later", 1)
			scenario = strings.Replace(scenario, "description: \"Service is broken\"", `line: 1
          description: "Service is broken"
          action: auto-fix
        - id: settled
          severity: warning
          file: other.txt
          description: "Deliberate fallback"`, 1)
			if mode == "green" || mode == "fallback" {
				scenario = strings.Replace(scenario, "id: broken-service", "id: settled", 1)
				scenario = strings.Replace(scenario, "Check the fallback later", "Check the fallback later (private fallback rationale)", 1)
				scenario = strings.Replace(scenario, `summary: "rereview"`, `  - id: repeated-with-different-id
          severity: warning
          file: other.txt
          description: "Deliberate fallback"
          action: auto-fix
      summary: "rereview private fallback rationale"
      tested: ["checked private fallback rationale"]
      testing_summary: "testing private fallback rationale"`, 1)
			}
			if mode == "extra-error" {
				scenario = strings.Replace(string(raw), "id: still-broken", "id: current-service-error", 1)
				scenario = strings.Replace(scenario, "Service is still broken after the fix", "Service is broken", 1)
				scenario = strings.ReplaceAll(scenario, "severity: warning", "severity: error")
			}
			if mode == "green" {
				scenario = strings.Replace(scenario, `new: "fixed\nend\n"`, `new: "fixed\nend\n"
      - path: excluded.txt
        old: "private fixture before"
        new: "private fixture after"`, 1)
			}
			if mode == "fallback" {
				scenario = strings.Replace(scenario, `new: "fixed\nend\n"`, "new: "+fmt.Sprintf("%q", "fixed\n"+strings.Repeat("large follow-up ", 3000)+"\nend\n"), 1)
			}
			if mode == "bun-local" {
				scenario = strings.Replace(scenario, `new: "fixed\nend\n"`, `new: "fixed\nend\n"
      - path: vendor/tool/version.txt
        old: "old-package"
        new: "new-package"`, 1)
			}
			if mode == "space-coverage" {
				scenario = strings.Replace(scenario, `summary: "rereview"`, `reviewed_paths: [.no-mistakes.yaml, other.txt, service.txt]
      summary: rereview`, 1)
			}
			if mode == "note-identity" {
				scenario = strings.Replace(scenario, "file: other.txt", `file: "private fallback rationale"`, 1)
			}
			if mode == "omitted" {
				scenario = strings.Replace(scenario, `summary: "rereview"`, "reviewed_paths: [other.txt]\n      summary: rereview", 1)
			}
			if mode == "mixed" {
				scenario = strings.Replace(scenario, "summary: \"rereview\"", `  - id: decision
          severity: warning
          file: other.txt
          description: "Which product behavior?"
          action: ask-user
      summary: "rereview"`, 1)
			}
			if err := os.WriteFile(agent, []byte(scenario), 0600); err != nil {
				t.Fatal(err)
			}
			h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: agent})
			events := filepath.Join(t.TempDir(), "checks")
			fast, full, format := "grep -q fixed service.txt", "true", ""
			if mode == "fast-failure" {
				fast = "false"
			}
			if mode == "full-failure" {
				full = "false"
			}
			if mode == "post-format" {
				format = "commands:\n  format: echo extra >> other.txt\n"
			}
			prepare := ""
			var bunDownloads *atomic.Int32
			installTrace := filepath.Join(t.TempDir(), "installs")
			if strings.HasPrefix(mode, "bun") {
				h.CommitChange("main", ".gitignore", "node_modules/\n", "ignore dependencies")
				manifest, input := "{}\n", "bun.lock"
				lock := `{"lockfileVersion":1,"workspaces":{"":{"name":"old-package"}},"packages":{}}` + "\n"
				if mode == "bun-local" {
					manifest, input = `{"dependencies":{"tool":"file:vendor/tool"}}`, "vendor/tool/version.txt"
					h.CommitChange("main", input, "old-package\n", "local dependency")
				}
				var bunBin string
				if mode == "bun" {
					var err error
					bunBin, err = exec.LookPath("bun")
					if err != nil {
						t.Skip("real Bun is not on PATH")
					}
					manifest = `{"dependencies":{"fixture-tool":"1.0.0"}}` + "\n"
					lock, bunDownloads = bunRegistryFixture(t)
				}
				h.CommitChange("main", "package.json", manifest, "manifest")
				h.CommitChange("main", "bun.lock", lock, "lock")
				prepare = "commands:\n  prepare: bun install --frozen-lockfile --prefer-offline --backend=copyfile --ignore-scripts\n"
				probe := `#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then echo 1.4.5; exit 0; fi
mkdir -p "$BUN_INSTALL_CACHE_DIR" node_modules
cp '` + input + `' node_modules/installed
echo "$BUN_INSTALL_CACHE_DIR" >> '` + installTrace + `'
`
				if mode == "bun-failure" {
					probe += "echo first-install-failure >&2\nexit 42\n"
				}
				fast = "cmp " + input + " node_modules/installed"
				full = fast
				if mode == "bun" {
					probe = fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$1" = install ]; then printf '%%s\n' "$BUN_INSTALL_CACHE_DIR" >> %s; fi
exec %s "$@"
`, shellQuote(installTrace), shellQuote(bunBin))
					full = `printf 'fixture dependency\n' | cmp - node_modules/fixture-tool/version.txt`
					fast = full + " && rm node_modules/fixture-tool/version.txt"
				}
				if err := os.WriteFile(filepath.Join(h.BinDir, "bun"), []byte(probe), 0755); err != nil {
					t.Fatal(err)
				}
			}
			ignore := ""
			if mode == "green" {
				ignore = "ignore_patterns: [excluded.txt]\n"
			}
			budget, autoFix := 1, ""
			if mode == "extra-error" {
				budget, autoFix = 2, "auto_fix:\n  review: 3\n"
			}
			earlierGate := ""
			if mode == "green" {
				earlierGate = "  - name: earlier\n    after: review\n    command: 'true'\n"
			}
			h.setTrustedConfig(ignore+prepare+autoFix+fmt.Sprintf(`allow_repo_commands: true
no_ci: true
review:
  rereview: delta_error_only
  max_fix_rounds: %d
  fix_check: echo fast $(git rev-parse HEAD) >> '%s'; %s
gates:
  - name: full
    after: lint
    require_success: true
    command: echo full $(git rev-parse HEAD) >> '%s'; %s
`, budget, events, fast, events, full)+earlierGate, "trusted checks")
			parent := "https://github.com/example/no-mistakes.git"
			fork := "https://github.com/example-fork/no-mistakes.git"
			forkDir := filepath.Join(t.TempDir(), "fork.git")
			if out, err := h.runGit(t.Context(), h.WorkDir, "clone", "--bare", h.UpstreamDir, forkDir); err != nil {
				t.Fatalf("seed fork: %v %s", err, out)
			}
			configureGitURLRewrite(t, h, fork, forkDir)
			configureGitURLRewrite(t, h, parent, h.UpstreamDir)
			if out, err := h.runGit(context.Background(), h.WorkDir, "remote", "set-url", "origin", parent); err != nil {
				t.Fatalf("set origin: %v %s", err, out)
			}
			ghLog := filepath.Join(filepath.Dir(h.AgentLog), "delta-pr.log")
			t.Setenv("FAKEAGENT_GH_MODE", "fork-pr")
			t.Setenv("FAKEAGENT_GH_LOG", ghLog)
			t.Setenv("FAKEAGENT_GH_PARENT", "example/no-mistakes")
			if mode == "delivery-retry" {
				original := filepath.Join(t.TempDir(), "gh")
				if err := os.Symlink(h.FakeAgent, original); err != nil {
					t.Fatal(err)
				}
				stub := filepath.Join(h.BinDir, "gh")
				if err := os.Remove(stub); err != nil {
					t.Fatal(err)
				}
				attempt := filepath.Join(t.TempDir(), "first-attempt")
				script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${1-} ${2-}" = 'pr create' ] && [ ! -f '%s' ]; then
  touch '%s'
  echo 'transient PR failure' >&2
  exit 1
fi
exec '%s' "$@"
`, attempt, attempt, original)
				if err := os.WriteFile(stub, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := h.Run("init", "--fork-url", fork); err != nil {
				t.Fatalf("init: %v %s", err, out)
			}
			branch := "feature/delta-" + mode
			h.startFeature(branch)
			h.CommitChange(branch, "other.txt", "deliberate\n", "fallback")
			if mode == "space-coverage" {
				h.CommitChange(branch, "service.txt ", "separate Git path\n", "add whitespace path")
			}
			if mode == "green" {
				h.CommitChange(branch, "excluded.txt", "private fixture before\n", "add ignored fixture")
			}
			h.CommitChange(branch, ".no-mistakes.yaml", ignore+prepare+format+autoFix+"review:\n  fix_check: exit 73\n", "untrusted check")
			if mode == "extra-error" {
				out, err := h.Run("axi", "run", "--intent", "Fix the broken service")
				trace, readErr := os.ReadFile(events)
				calls := strings.Fields(string(trace))
				if readErr != nil || len(calls) != 4 || calls[0] != "fast" || calls[2] != "fast" || h.fixerTurns() != 2 || !strings.Contains(axiStatus(t, h), "Service is broken") {
					t.Fatalf("a still-reported selected error must get the second fix, then stay outstanding: %s %v %s", trace, err, out)
				}
				return
			}
			if out, err := h.Run("axi", "run", "--intent", "Fix the broken service"); err != nil || !strings.Contains(out, "broken-service") {
				t.Fatalf("initial gate: %v %s", err, out)
			}
			respond := []string{"axi", "respond", "--action", "fix", "--findings", "broken-service", "--ignore", "settled", "--ignore-reasons"}
			if _, err := h.Run(append(respond, `{"broken-service":"not ignored"}`)...); err == nil {
				t.Fatal("reason for a selected item accepted")
			}
			out, err := h.Run(append(respond, `{"settled":"private fallback rationale"}`)...)
			if mode == "bun-failure" {
				run := h.WaitForRun(branch, 120*time.Second)
				installs, readErr := os.ReadFile(installTrace)
				log, _ := h.Run("axi", "logs", "--step", "review", "--full")
				if readErr != nil || len(strings.Fields(string(installs))) != 1 || run.Status != types.RunFailed || h.fixerTurns() != 0 || !strings.Contains(log, "first-install-failure") {
					t.Fatalf("failed warm install must surface once, before invoking the fixer: state=%s installs=%q log=%s", run.Status, installs, log)
				}
				return
			}
			if mode == "note-identity" {
				run := h.WaitForRun(branch, 30*time.Second)
				trace, readErr := os.ReadFile(events)
				reason := deref(run.Error)
				if readErr != nil || run.Status != types.RunFailed || !strings.Contains(reason, "overlaps an output identity") || strings.Contains(reason, "private fallback rationale") || len(strings.Fields(string(trace))) != 2 {
					t.Fatalf("ambiguous identity must fail before the full check without echoing the value: %s %s %s %v", run.Status, reason, trace, err)
				}
				return
			}
			if h.fixerTurns() != 1 {
				t.Fatalf("wanted one fix: %v %s", err, out)
			}
			var usedDelta, reviewerSawNote bool
			for _, inv := range h.AgentInvocations() {
				fixer := strings.Contains(inv.Prompt, fixRoundLimitFixerMarker)
				reviewer := strings.Contains(inv.Prompt, "Review the code changes and return structured findings")
				if fixer && (!strings.Contains(inv.Prompt, `anchor "service.txt":1 "broken service"`) || !strings.Contains(inv.Prompt, "private fallback rationale")) {
					t.Fatal("fixer did not get exact context and private ignore note")
				}
				if !fixer && !reviewer && strings.Contains(inv.Prompt, "private fallback rationale") {
					t.Fatal("Review ignore note reached another step's agent")
				}
				if reviewer && strings.Contains(inv.Prompt, "private fallback rationale") {
					reviewerSawNote = true
				}
				if reviewer && strings.Contains(inv.Prompt, "Delta-first re-review (") {
					usedDelta = true
					_, data, _ := strings.Cut(inv.Prompt, "Current base-to-head change counts")
					data, _, _ = strings.Cut(data, "Previous rounds")
					if !strings.Contains(data, "+fixed") || strings.Contains(data, "excluded.txt") || strings.Contains(data, "private fixture") {
						t.Fatal("delta patch or stats did not match the trusted reviewable scope")
					}
				}
			}
			if (mode == "green" && !usedDelta) || (mode == "fallback" && usedDelta) {
				t.Fatalf("wrong review route for %s: delta=%t", mode, usedDelta)
			}
			if (mode == "green" || mode == "fallback") && !reviewerSawNote {
				t.Fatal("the follow-up reviewer did not receive the private note")
			}
			trace, readErr := os.ReadFile(events)
			if readErr != nil {
				t.Fatalf("missing check: %v %s", err, out)
			}
			calls := strings.Fields(string(trace))
			switch mode {
			case "space-coverage":
				if len(calls) != 2 || !strings.Contains(axiStatus(t, h), "complete-coverage") {
					t.Fatalf("omitting the whitespace-distinct path must park with a continuation: %s %v %s", trace, err, out)
				}
				if reply, err := h.Run("axi", "respond", "--action", "approve"); err == nil || !strings.Contains(reply, "complete coverage") {
					t.Fatalf("approval accepted aliased paths: %v %s", err, reply)
				}
				before, _ := findStep(h.ActiveRun(branch).Steps, types.StepReview)
				if reply, err := h.Run("axi", "respond", "--action", "complete-coverage"); err != nil || !strings.Contains(axiStatus(t, h), "complete-coverage") {
					t.Fatalf("continuation should remain parked when the exact path still is not covered: %v %s", err, reply)
				}
				after, _ := findStep(h.ActiveRun(branch).Steps, types.StepReview)
				if after.LatestRoundID == before.LatestRoundID || !strings.Contains(deref(after.FindingsJSON), "Check the fallback later") {
					t.Fatalf("continuation must record a new coverage round without losing the disclosure: %+v", after)
				}
				return
			case "mixed", "same-file", "fast-failure", "omitted":
				want := map[string]string{"mixed": "Which product behavior?", "same-file": "Service is broken", "omitted": "Service is broken", "fast-failure": "review.fix_check failed"}[mode]
				if len(calls) != 2 || calls[0] != "fast" || !strings.Contains(axiStatus(t, h), want) {
					t.Fatalf("Review must stay parked on %q: %s %s", want, trace, out)
				}
				if mode == "omitted" {
					for i := 0; i < 2; i++ {
						if reply, err := h.Run("axi", "respond", "--action", "approve"); err == nil || !strings.Contains(reply, "complete coverage") {
							t.Fatalf("uncovered head accepted by approval: %v %s", err, reply)
						}
						if i == 0 {
							if reply, err := h.Run("daemon", "restart", "--force"); err != nil {
								t.Fatalf("restart parked daemon: %v %s", err, reply)
							}
						}
					}
				}
				if status := axiStatus(t, h); strings.Contains(status, "Deliberate fallback") {
					t.Fatalf("declined finding retained after fix dispatch: %s", status)
				}
				if mode == "same-file" {
					if reply, err := h.Run("axi", "respond", "--action", "fix", "--findings", "broken-service"); err == nil || !strings.Contains(reply, "fix_rounds_exhausted") {
						t.Fatalf("exhausted budget not enforced: %s", reply)
					}
				}
				return
			}
			if len(calls) != 4 || calls[0] != "fast" || calls[2] != "full" || calls[1] != calls[3] {
				t.Fatalf("wanted one focused and one full check at same commit: %s %s", trace, out)
			}
			if mode == "full-failure" {
				for _, action := range []string{"approve", "skip", "fix"} {
					args := []string{"axi", "respond", "--action", action}
					if action == "fix" {
						args = append(args, "--add-finding", `{"description":"Repair the complete check","severity":"error","action":"auto-fix"}`)
					}
					answer, err := h.Run(args...)
					if err != nil && strings.HasPrefix(answer, `error: "start daemon: read response: daemon health did not reply within `) {
						answer, err = h.Run(args...)
					}
					if err == nil {
						t.Fatalf("failed full gate accepted %s: %s", action, answer)
					}
					if !strings.Contains(answer, "required gate") {
						t.Fatalf("could not verify required gate refusal for %s: %v %s", action, err, answer)
					}
				}
				return
			}
			run := h.WaitForRun(branch, 120*time.Second)
			if mode == "delivery-retry" {
				if run.Status != types.RunFailed || !strings.Contains(deref(run.Error), "transient PR failure") {
					t.Fatalf("expected transient PR failure after the full gate: %s %v %s", run.Status, err, out)
				}
				if reply, err := h.runGit(t.Context(), h.WorkDir, "fetch", forkDir, branch); err != nil {
					t.Fatalf("fetch published head: %v %s", err, reply)
				}
				if reply, err := h.runGit(t.Context(), h.WorkDir, "merge", "--ff-only", "FETCH_HEAD"); err != nil {
					t.Fatalf("adopt published head: %v %s", err, reply)
				}
				if reply, err := h.Run("axi", "retry", "--run", run.ID); err != nil {
					t.Fatalf("retry delivery: %v %s", err, reply)
				}
				retried := h.WaitForRun(branch, 120*time.Second)
				checks, readErr := os.ReadFile(events)
				if readErr != nil || retried.ID == run.ID || retried.Status != types.RunCompleted || retried.HeadSHA != run.HeadSHA || retried.PRURL == nil || string(checks) != string(trace) {
					t.Fatalf("retry must publish the same head without repeating validation: %s %v %s", retried.Status, readErr, checks)
				}
				return
			}
			if mode == "post-format" {
				if run.Status != types.RunFailed || !strings.Contains(deref(run.Error), "required gate") {
					t.Fatalf("published after formatting: %s %s", run.Status, out)
				}
				return
			}
			if err != nil || run.Status != types.RunCompleted || run.HeadSHA != calls[3] {
				t.Fatalf("green head: %s %v %s", run.Status, err, out)
			}
			if mode == "bun" {
				raw, err := os.ReadFile(installTrace)
				dirs := strings.Split(strings.TrimSpace(string(raw)), "\n")
				if err != nil || len(dirs) != 3 || len(filepath.Base(dirs[0])) != 64 || dirs[0] != dirs[1] || dirs[1] != dirs[2] || bunDownloads.Load() != 1 {
					t.Fatalf("wanted one download and three installs using one warm package cache: %d downloads, %q %v", bunDownloads.Load(), raw, err)
				}
			}
			if mode == "bun-local" {
				raw, err := os.ReadFile(installTrace)
				dirs := strings.Fields(string(raw))
				if err != nil || len(dirs) < 3 {
					t.Fatalf("local dependency must reinstall before each check: %q %v", raw, err)
				}
				for _, dir := range dirs {
					if !strings.HasPrefix(filepath.Base(dir), "cold-") {
						t.Fatalf("local dependency used a shared cache: %s", dir)
					}
				}
			}
			if _, err := os.Stat(ghLog); err != nil {
				log, _ := h.Run("axi", "logs", "--step", "pr", "--full")
				t.Fatalf("no PR submitted: %s\n%s", log, out)
			}
			body := createdPRBody(t, readGHStubInvocations(t, ghLog))
			_, disclosed, hasDisclosures := strings.Cut(body, "Disclosed for follow-up")
			disclosed, _, _ = strings.Cut(disclosed, "</details>")
			if !hasDisclosures || !strings.Contains(disclosed, "Check the fallback later") || strings.Contains(body, "private fallback rationale") || strings.Contains(disclosed, "Deliberate fallback") {
				t.Fatalf("unexpected PR disclosure: %s", body)
			}
			if mode == "green" {
				if reply, err := h.Run("eval", "capture", run.ID); err != nil {
					t.Fatalf("capture published review: %v %s", err, reply)
				}
				paths, _ := filepath.Glob(filepath.Join(h.NMHome, "eval", "cases", "*", "original", "rounds.json"))
				var foundDisclosure, foundTesting bool
				for _, path := range paths {
					raw, err := os.ReadFile(path)
					if err != nil || strings.Contains(string(raw), "private fallback rationale") {
						t.Fatalf("portable review leaked its private note: %v %s", err, raw)
					}
					foundDisclosure = foundDisclosure || strings.Contains(string(raw), "Check the fallback later")
					foundTesting = foundTesting || strings.Contains(string(raw), "testing [private note removed]") && strings.Contains(string(raw), "checked [private note removed]")
				}
				if !foundDisclosure || !foundTesting {
					t.Fatal("expected the surviving disclosure and sanitized testing prose")
				}
				if err := os.WriteFile(agent, []byte(strings.ReplaceAll(scenario, "private fallback rationale", "synthetic replay text")), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("FAKEAGENT_FIXTURE", "")
				priorInvocations := len(h.AgentInvocations())
				store, err := eval.Open(filepath.Join(h.NMHome, "eval"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				for _, policy := range []string{"full", "delta_error_only"} {
					_, results, err := eval.Replay(t.Context(), store, eval.ReplayOptions{Set: "all", Candidate: eval.Candidate{Agent: types.AgentClaude, Model: "fixture"}, Repeats: 1, Rereview: policy})
					if err != nil {
						t.Fatalf("%s fixture replay: %v: %+v", policy, err, results)
					}
					var followup bool
					for _, result := range results {
						if !strings.Contains(result.FindingsJSON, "Check the fallback later") {
							continue
						}
						followup = true
						if repeat := strings.Contains(result.FindingsJSON, "Deliberate fallback"); repeat != (policy == "full") {
							t.Fatalf("%s replay did not honor its decline policy: %s", policy, result.FindingsJSON)
						}
					}
					if !followup {
						t.Fatalf("%s did not replay the captured follow-up: %+v", policy, results)
					}
				}
				for _, inv := range h.AgentInvocations()[priorInvocations:] {
					if strings.Contains(inv.Prompt, "private fallback rationale") {
						t.Fatal("private note reached a replay agent")
					}
				}
			}
			t.Logf("published %s; checks: %s", run.HeadSHA, trace)
		})
	}
}

func reviewGateParked(status types.StepStatus) bool {
	return status == types.StepStatusAwaitingApproval || status == types.StepStatusFixReview
}
