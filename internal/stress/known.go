package stress

import "strings"

// knownIssue is an open upstream issue that the harness recognises from the
// text of a panic or an error. Only a finding whose kind and text both match
// is labelled with the issue; anything else is a new problem.
type knownIssue struct {
	// Issue is the upstream issue, such as "#2".
	Issue string
	// Kind is the finding kind the issue shows up as.
	Kind string
	// Match is text that the finding's detail contains.
	Match string
	// CodeLocation names the engine code behind the issue.
	CodeLocation string
}

// knownIssues is the only place that ties findings to upstream issues.
// Remove an entry when its issue is closed, so that the problem counts as
// new if it comes back.
//
// It is empty while no open issue shows up in the stress run.
var knownIssues []knownIssue

// matchKnownIssue returns the known issue that a finding of this kind with
// this detail text belongs to.
func matchKnownIssue(kind, detail string) (knownIssue, bool) {
	for _, known := range knownIssues {
		if known.Kind == kind && strings.Contains(detail, known.Match) {
			return known, true
		}
	}
	return knownIssue{}, false
}
