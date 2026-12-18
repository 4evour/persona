package prfacts_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/prfacts"
)

func TestCommentedReviewFailureReportsAreActionable(t *testing.T) {
	for _, body := range []string{
		"CI failed",
		"All CI checks are failing.",
		"Tests: ❌ failed",
		"Build is red!",
		"Lint: failure",
		"Coverage failed",
		"Coverage report: failure",
		"Verification completed.\nCI failed",
		"Automated independent semantic review found no blocking defects.\nLocal checks completed:\n- `CI failed`",
	} {
		if prfacts.ReviewLooksInformational(body) {
			t.Errorf("failure report was treated as informational: %q", body)
		}
	}
	for _, body := range []string{"CI passed", "All tests are green", "Coverage: 98.5%", "LGTM"} {
		if !prfacts.ReviewLooksInformational(body) {
			t.Errorf("routine status was treated as actionable: %q", body)
		}
	}
}

// A failure status line reports a failure wherever it stands, routine statuses do not, and the no-wake marker is read
// whatever its case and spacing.
func TestFeedbackFailuresAndOptOut(t *testing.T) {
	if !prfacts.FeedbackReportsFailure("Thanks.\n## ❌ CI failed") || prfacts.FeedbackReportsFailure("CI passed\nLGTM") {
		t.Error("a failure status line is misread")
	}
	if !prfacts.FeedbackNoWake("Rerun. <!-- \n\t PeRsOnA : NO-WAKE \t-->") || prfacts.FeedbackNoWake("Rerun. <!-- persona -->") {
		t.Error("the no-wake marker is misread")
	}
	if !prfacts.BotReviewAuthor("ci-helper[bot]", "") || !prfacts.BotReviewAuthor("helper", "Bot") || prfacts.BotReviewAuthor("someone", "User") {
		t.Error("a bot author is misread")
	}
	if !prfacts.WriteAssociation(" member ") || prfacts.WriteAssociation("CONTRIBUTOR") {
		t.Error("a write association is misread")
	}
}
