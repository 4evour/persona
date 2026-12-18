package prfacts

import (
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// How the feedback on a pull request reads: who wrote it, whether it only acknowledges or reports a routine status,
// whether it reports a failure, and whether it asks not to wake the Agent.

// BotReviewAuthor says whether the author of a review or comment, by login and user type, is a bot.
func BotReviewAuthor(login, userType string) bool {
	return strings.EqualFold(strings.TrimSpace(userType), "Bot") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(login)), "[bot]")
}

// WriteAssociation says whether an author's association with the repository lets them write to it.
func WriteAssociation(assoc string) bool {
	switch strings.ToUpper(strings.TrimSpace(assoc)) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	default:
		return false
	}
}

const (
	checkStatusPrefix    = `(?:(?:all )?ci(?: checks?| status)?|all checks|checks|(?:all )?tests|test suite|build|lint)(?:: ?| (?:has |have |is |are )?)`
	coverageStatusPrefix = `(?:code )?coverage(?: report)?(?:: ?| (?:is )?)`
)

var (
	checkStatusLine    = lazyre.New(`^` + checkStatusPrefix + `(?:✅ ?)?(?:passed|passing|green|succeeded|successful|success|pending|complete|completed)$`)
	coverageStatusLine = lazyre.New(`^` + coverageStatusPrefix + `(?:[0-9]+(?:\.[0-9]+)?%|updated|passed|unchanged)$`)
	failureStatusLine  = lazyre.New(`^(?:` + checkStatusPrefix + `|` + coverageStatusPrefix + `)(?:❌ ?)?(?:failed|failing|red|failure)\b`)
	feedbackNoWake     = lazyre.New(`(?i)<!--[[:space:]]*persona[[:space:]]*:[[:space:]]*no-wake[[:space:]]*-->`)
	watcherReviewLine  = lazyre.New("^automated independent semantic review(?: at `[0-9a-f]+`)? found no blocking defects$")
	watcherCheckLine   = lazyre.New("^- `[^`]+`$")
)

// ReviewLooksInformational says whether a commented review only acknowledges or reports a routine status: whole
// acknowledgments and known status lines match. Any additional finding keeps the review actionable.
func ReviewLooksInformational(body string) bool {
	watcher := false
	for line := range strings.SplitSeq(body, "\n") {
		if feedbackLineReportsFailure(line) {
			return false
		}
		line = normalizedFeedbackLine(line)
		switch line {
		case "", "lgtm", "looks good", "looks good to me", "approved", "ship it", "thanks", "thank you", "great work", "nice work",
			"all green", "qa passed", "verified", "verified on a separate machine", "no blocking defects",
			"no blocking issues", "found no blocking defects", "found no blocking issues", "no defects found", "no issues found", "nothing blocking",
			"the watcher merged current main into the same-repository branch to resolve the stale base. the new head will be reviewed",
			"the verification branch was behind main. the watcher merged current main into the same-repository branch and will review the new head":
			continue
		}
		if watcherReviewLine.MatchString(line) {
			watcher = true
			continue
		}
		if watcher {
			switch line {
			case "local checks completed", "- no additional successful lanes",
				"this records only the checks listed above; it does not claim unrun device or visual acceptance",
				"semantic-only mode: no full build/vet, cross-platform, build-tag or full-test suite was run. only the lightweight checks listed above and the exact-head merge gates apply",
				"screenshot acceptance was not performed: no ui evidence adapter is configured":
				continue
			}
			if watcherCheckLine.MatchString(line) {
				continue
			}
		}
		if !checkStatusLine.MatchString(line) && !coverageStatusLine.MatchString(line) {
			return false
		}
	}
	return true
}

func normalizedFeedbackLine(line string) string {
	return strings.Trim(strings.ToLower(strings.Join(strings.Fields(line), " ")), " .!:✅👍🎉*_")
}

// FeedbackReportsFailure says whether body has an explicit failure status line, which bypasses the comment batch window.
func FeedbackReportsFailure(body string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if feedbackLineReportsFailure(line) {
			return true
		}
	}
	return false
}

func feedbackLineReportsFailure(line string) bool {
	line = strings.TrimLeft(strings.TrimSpace(line), "#>-*`❌ ")
	return failureStatusLine.MatchString(normalizedFeedbackLine(line))
}

// FeedbackNoWake says whether body opts out of waking the Agent (<!-- persona: no-wake -->).
func FeedbackNoWake(body string) bool { return feedbackNoWake.MatchString(body) }
