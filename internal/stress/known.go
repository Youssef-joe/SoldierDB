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
var knownIssues = []knownIssue{
	{
		Issue: "#2",
		Kind:  FindingPanic,
		Match: "pager: page data too large",
		CodeLocation: "engine/btree/tree.go Tree.insertLeaf and Tree.insertInternal split an overfull node at len(keys)/2 by entry count, " +
			"so one half can still exceed the page; engine/pager/pager.go Pager.Put then panics on data larger than PageSize. " +
			"engine/db/tx.go Tx.commit does not call pager.Abort when this happens, which leaves the pager transaction open " +
			"(the \"transaction already active\" error on the next write).",
	},
	{
		// A file whose size is not a whole number of pages: the torn
		// trailing page.
		Issue:        "#5",
		Kind:         FindingInvariant,
		Match:        "pager: corrupt or incompatible database file: size ",
		CodeLocation: "engine/pager/pager.go Open rejects a file whose size is not a multiple of the page size instead of ignoring the torn trailing page.",
	},
}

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
