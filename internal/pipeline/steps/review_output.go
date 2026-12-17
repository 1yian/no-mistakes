package steps

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

type reviewOutputPolicy struct {
	redact   func(string) string
	declined map[string]bool
}

func (p reviewOutputPolicy) parse(result *agent.Result) (Findings, error) {
	findings, err := parseReviewAnalyzerOutput(result)
	if err != nil {
		return findings, err
	}
	items := findings.Items[:0]
	for _, item := range findings.Items {
		if p.declined[pipeline.FindingDecisionKey(item)] {
			continue
		}
		for _, field := range []*string{&item.ID, &item.File, &item.Description, &item.Source, &item.UserInstructions, &item.DriverInstructions, &item.ReviewScope, &item.Category, &item.Check, &item.CheckID} {
			*field = p.redact(*field)
		}
		if !p.declined[pipeline.FindingDecisionKey(item)] {
			items = append(items, item)
		}
	}
	findings.Items = items
	findings.Summary = p.redact(findings.Summary)
	findings.RiskRationale = p.redact(findings.RiskRationale)
	for i := range findings.WithdrawnFindings {
		item := &findings.WithdrawnFindings[i]
		item.ID = p.redact(item.ID)
		item.Reason = p.redact(item.Reason)
	}
	return findings, nil
}

func reviewNoteRedactor(rounds []*db.StepRound) func(string) string {
	variants := map[string]bool{}
	for _, round := range rounds {
		if round.IgnoreReasons == nil {
			continue
		}
		var notes map[string]string
		if json.Unmarshal([]byte(*round.IgnoreReasons), &notes) != nil {
			continue
		}
		for _, note := range notes {
			clean := sanitizePromptText(note)
			quoted := strconv.Quote(clean)
			for _, phrase := range []string{note, clean, quoted[1 : len(quoted)-1]} {
				if phrase != "" {
					variants[phrase] = true
				}
			}
		}
	}
	var phrases []string
	for phrase := range variants {
		phrases = append(phrases, phrase)
	}
	slices.SortFunc(phrases, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	var replacements []string
	for _, phrase := range phrases {
		replacements = append(replacements, phrase, "[private note removed]")
	}
	return strings.NewReplacer(replacements...).Replace
}
