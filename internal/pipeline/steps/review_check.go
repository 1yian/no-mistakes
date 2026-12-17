package steps

import (
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func checkReviewFix(sctx *pipeline.StepContext, summary string) (*pipeline.StepOutcome, error) {
	head := sctx.Run.HeadSHA
	if err := cleanCheckHead(sctx, head); err != nil {
		return nil, err
	}
	if err := ensurePrepared(sctx, types.StepReview); err != nil {
		return nil, fmt.Errorf("prepare review.fix_check: %w", err)
	}
	sctx.Log("running review.fix_check at " + head)
	output, code, err := runStepShellCommand(sctx, sctx.ReviewPolicy.FixCheck)
	if err != nil {
		return nil, fmt.Errorf("run review.fix_check: %w", err)
	}
	if err := cleanCheckHead(sctx, head); err != nil {
		return nil, fmt.Errorf("review.fix_check changed its inputs: %w", err)
	}
	if code == 0 {
		return nil, nil
	}
	evidence := logCommandOutput(sctx, output, "review.fix_check", types.StepReview)
	if code < 0 || code == 126 || code == 127 {
		return nil, fmt.Errorf("review.fix_check unavailable (exit %d)", code)
	}
	findings := Findings{Items: []Finding{{Action: types.ActionAskUser, Severity: types.FindingSeverityError, Description: fmt.Sprintf("review.fix_check failed at %s (exit %d); see Review log", head, code)}}, Summary: evidence, Tested: []string{sctx.ReviewPolicy.FixCheck}, TestedHeadSHA: head}
	raw, err := types.MarshalFindingsJSON(findings)
	return &pipeline.StepOutcome{Findings: raw, NeedsApproval: true, ExitCode: code, FixSummary: summary}, err
}
