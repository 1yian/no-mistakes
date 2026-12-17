package steps

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/reviewqa"
)

var errReviewNoteIdentity = errors.New("private Review note overlaps an output identity")

type reviewOutputPolicy struct {
	redact          func(string) string
	declined        map[string]bool
	originalReports []Finding
}

func (p *reviewOutputPolicy) parse(result *agent.Result) (Findings, error) {
	findings, err := parseReviewAnalyzerOutput(result)
	if err != nil {
		return findings, err
	}
	var originalReports []Finding
	items := findings.Items[:0]
	for _, item := range findings.Items {
		if p.declined[pipeline.FindingDecisionKey(item)] {
			continue
		}
		if reviewNoteEcho(p.redact, item.ID, item.File, item.Severity, item.Action, item.Source, item.ReviewScope, item.Category, item.Check, item.CheckID) {
			return Findings{}, errReviewNoteIdentity
		}
		if description := p.redact(item.Description); description != item.Description {
			originalReports = append(originalReports, item)
			item.Description = description
		}
		item.UserInstructions = p.redact(item.UserInstructions)
		item.DriverInstructions = p.redact(item.DriverInstructions)
		items = append(items, item)
	}
	findings.Items = items
	if reviewNoteEcho(p.redact, findings.RiskLevel, findings.RiskScope) || reviewNoteEcho(p.redact, findings.ReviewedPaths...) {
		return Findings{}, errReviewNoteIdentity
	}
	findings.Summary = p.redact(findings.Summary)
	findings.RiskRationale = p.redact(findings.RiskRationale)
	findings.TestingSummary = p.redact(findings.TestingSummary)
	for i, tested := range findings.Tested {
		findings.Tested[i] = p.redact(tested)
	}
	for i := range findings.WithdrawnFindings {
		item := &findings.WithdrawnFindings[i]
		if reviewNoteEcho(p.redact, item.ID) {
			return Findings{}, errReviewNoteIdentity
		}
		item.Reason = p.redact(item.Reason)
	}
	findings.Artifacts = nil
	findings.Scenarios = nil
	findings.Verdict = ""
	findings.TestedHeadSHA = ""
	findings.UnvalidatedSinceSHA = ""
	findings.ReviewCoverageScope = nil
	p.originalReports = append(p.originalReports, originalReports...)
	return findings, nil
}

func reviewNoteEcho(redact func(string) string, fields ...string) bool {
	for _, field := range fields {
		if redact(field) != field {
			return true
		}
	}
	return false
}

func sanitizeReviewConversation(conv reviewqa.Conversation, redact func(string) string) (reviewqa.Conversation, error) {
	clean := func(q *reviewqa.Question, answer **reviewqa.Answer) error {
		if reviewNoteEcho(redact, q.ID, q.File) {
			return errReviewNoteIdentity
		}
		q.Question = redact(q.Question)
		q.Reason = redact(q.Reason)
		q.Area = redact(q.Area)
		q.Options = slices.Clone(q.Options)
		for i := range q.Options {
			q.Options[i] = redact(q.Options[i])
		}
		if *answer != nil {
			copy := **answer
			copy.Answer = redact(copy.Answer)
			copy.AnsweredBy = redact(copy.AnsweredBy)
			*answer = &copy
		}
		return nil
	}
	for i := range conv.Entries {
		entry := &conv.Entries[i]
		if err := clean(&entry.Question, &entry.Answer); err != nil {
			return reviewqa.Conversation{}, err
		}
	}
	for i := range conv.Asks {
		ask := &conv.Asks[i]
		if err := clean(&ask.Question, &ask.Answer); err != nil {
			return reviewqa.Conversation{}, err
		}
	}
	for i := range conv.Notes {
		conv.Notes[i] = redact(conv.Notes[i])
	}
	return conv, nil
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
