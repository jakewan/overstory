package backlog

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jakewan/overstory/internal/github"
	"github.com/jakewan/overstory/internal/reduce"
)

func labeledIssue(num, inactiveDays int, labels ...string) github.Issue {
	is := issueInactive(num, inactiveDays)
	is.Labels = labels
	return is
}

func TestReduceDeferredMatchesConfiguredLabels(t *testing.T) {
	issues := []github.Issue{
		labeledIssue(1, 50, "blocked"),
		labeledIssue(2, 50, "bug"), // not a deferred label
		labeledIssue(3, 50, "deferred"),
	}
	facts := ReduceDeferred(issues, "acme/widgets", 3, []string{"deferred", "blocked"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if !facts.Configured {
		t.Error("Configured = false, want true")
	}
	if facts.DeferredCount != 2 {
		t.Errorf("DeferredCount = %d, want 2", facts.DeferredCount)
	}
	if len(facts.DeferredIssues) != 2 {
		t.Fatalf("listed %d, want 2", len(facts.DeferredIssues))
	}
}

func TestReduceDeferredCaseInsensitive(t *testing.T) {
	// Configured "deferred" matches an issue labeled "DEFERRED"; the matched
	// label echoes the issue's original casing.
	issues := []github.Issue{labeledIssue(1, 50, "DEFERRED")}
	facts := ReduceDeferred(issues, "acme/widgets", 1, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.DeferredCount != 1 {
		t.Fatalf("DeferredCount = %d, want 1 (case-insensitive)", facts.DeferredCount)
	}
	if got := facts.DeferredIssues[0].MatchedLabels; len(got) != 1 || got[0] != "DEFERRED" {
		t.Errorf("MatchedLabels = %v, want [DEFERRED] (original casing echoed)", got)
	}
}

func TestReduceDeferredMultipleLabelsOnOneIssue(t *testing.T) {
	// An issue carrying several deferred labels appears once, with all matches
	// listed in deterministic (sorted) order.
	issues := []github.Issue{labeledIssue(1, 50, "blocked", "bug", "deferred")}
	facts := ReduceDeferred(issues, "acme/widgets", 1, []string{"deferred", "blocked"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.DeferredCount != 1 {
		t.Fatalf("DeferredCount = %d, want 1 (one issue, multiple matches)", facts.DeferredCount)
	}
	got := facts.DeferredIssues[0].MatchedLabels
	if len(got) != 2 || got[0] != "blocked" || got[1] != "deferred" {
		t.Errorf("MatchedLabels = %v, want [blocked deferred] (sorted, 'bug' excluded)", got)
	}
}

func TestReduceDeferredNotConfigured(t *testing.T) {
	// With no configured labels the reduction is a no-op, but the window counts
	// are still populated for a stable shape — and the slices are non-nil so they
	// serialize as [] rather than null.
	issues := []github.Issue{labeledIssue(1, 50, "blocked")}
	facts := ReduceDeferred(issues, "acme/widgets", 500, nil, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.Configured {
		t.Error("Configured = true, want false (no labels)")
	}
	if facts.DeferredCount != 0 || len(facts.DeferredIssues) != 0 {
		t.Errorf("DeferredCount=%d list=%d, want 0/0", facts.DeferredCount, len(facts.DeferredIssues))
	}
	if facts.FetchedCount != 1 {
		t.Errorf("FetchedCount = %d, want 1 (counts populated even when not configured)", facts.FetchedCount)
	}
	if facts.OpenIssueCount != 500 || !facts.FetchTruncated {
		t.Errorf("OpenIssueCount=%d FetchTruncated=%v, want 500/true", facts.OpenIssueCount, facts.FetchTruncated)
	}
	if facts.DeferredIssues == nil || facts.ConfiguredLabels == nil {
		t.Error("DeferredIssues/ConfiguredLabels are nil; want non-nil empty slices (serialize as [])")
	}
}

func TestReduceDeferredListTruncationAndOrder(t *testing.T) {
	// Most-inactive first; the list is capped at the limit while the count is not.
	issues := []github.Issue{
		labeledIssue(1, 40, "deferred"),
		labeledIssue(2, 100, "deferred"),
		labeledIssue(3, 70, "deferred"),
	}
	facts := ReduceDeferred(issues, "acme/widgets", 3, []string{"deferred"}, DeferredMostInactive, 2, github.Capabilities{}, now)
	if facts.DeferredCount != 3 {
		t.Errorf("DeferredCount = %d, want 3 (count not capped)", facts.DeferredCount)
	}
	if !facts.ListTruncated {
		t.Error("ListTruncated = false, want true (3 deferred, limit 2)")
	}
	if len(facts.DeferredIssues) != 2 {
		t.Fatalf("listed %d, want 2", len(facts.DeferredIssues))
	}
	if facts.DeferredIssues[0].Number != 2 || facts.DeferredIssues[1].Number != 3 {
		t.Errorf("order = [%d,%d], want [2,3] (most-inactive first)",
			facts.DeferredIssues[0].Number, facts.DeferredIssues[1].Number)
	}
}

// TestReduceDeferredRecentlyActiveOrder pins the order a caller resuming recent work
// asks for, including that the limit then drops the longest-inactive issue.
func TestReduceDeferredRecentlyActiveOrder(t *testing.T) {
	morning, evening := labeledIssue(4, 40, "deferred"), labeledIssue(1, 40, "deferred")
	evening.LastActivityAt = morning.LastActivityAt.Add(time.Hour)
	issues := []github.Issue{
		labeledIssue(2, 100, "deferred"),
		morning,
		evening,
		labeledIssue(6, 70, "deferred"),
		labeledIssue(5, 70, "deferred"),
	}
	facts := ReduceDeferred(issues, "acme/widgets", len(issues), []string{"deferred"}, DeferredRecentlyActive, 4, github.Capabilities{}, now)
	got := make([]int, 0, len(facts.DeferredIssues))
	for _, is := range facts.DeferredIssues {
		got = append(got, is.Number)
	}
	// #1 leads #4 by an hour within one day; #5 and #6 tie and fall back to number.
	if want := []int{1, 4, 5, 6}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if !facts.ListTruncated || facts.DeferredCount != len(issues) {
		t.Errorf("listTruncated = %v, count = %d; want true and %d", facts.ListTruncated, facts.DeferredCount, len(issues))
	}
}

func TestReduceDeferredTieBreakByNumber(t *testing.T) {
	issues := []github.Issue{
		labeledIssue(5, 50, "deferred"),
		labeledIssue(2, 50, "deferred"),
	}
	facts := ReduceDeferred(issues, "acme/widgets", 2, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.DeferredIssues[0].Number != 2 {
		t.Errorf("tie not broken by number ascending: got %d first, want 2", facts.DeferredIssues[0].Number)
	}
}

// TestReduceDeferredBodyRefsSplitsForeignReferences pins that a parked issue's
// references into other repositories, or forks, never read as local numbers: they
// travel in BodyRefsExternal, while one qualified with the surveyed repository's own
// name stays in BodyRefs.
func TestReduceDeferredBodyRefsSplitsForeignReferences(t *testing.T) {
	parked := labeledIssue(1, 50, "deferred")
	parked.BodyText = "Waits on other/lib#87650, bob#4, and acme/widgets#3."

	facts := ReduceDeferred([]github.Issue{parked}, "acme/widgets", 1, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	got := facts.DeferredIssues[0]
	if !reflect.DeepEqual(got.BodyRefs, []int{3}) {
		t.Errorf("BodyRefs = %v, want [3]", got.BodyRefs)
	}
	want := []reduce.ForeignRef{{ForkOwner: "bob", Number: 4}, {Repo: "other/lib", Number: 87650}}
	if !reflect.DeepEqual(got.BodyRefsExternal, want) {
		t.Errorf("BodyRefsExternal = %+v, want %+v", got.BodyRefsExternal, want)
	}
}

// TestReduceDeferredBodyRefs pins the body-citation signal: each deferred issue
// carries the distinct #N references parsed from its body (the rendered plaintext
// bodyText), PR references and the issue's own number excluded. The self-exclusion
// is checked both alongside real refs and alone (where it empties the slice, which
// must stay non-nil so it serializes as []).
func TestReduceDeferredBodyRefs(t *testing.T) {
	withRefs := labeledIssue(1, 50, "deferred")
	// Plaintext body: a duplicate ref, a PR reference, and a self-reference.
	withRefs.BodyText = "Blocked by #10 and #11. Also tracks #10. Self ref #1. Needs PR #99 first."
	selfOnly := labeledIssue(7, 50, "deferred")
	selfOnly.BodyText = "Depends on #7 only."

	facts := ReduceDeferred([]github.Issue{withRefs, selfOnly}, "acme/widgets", 2, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.DeferredCount != 2 {
		t.Fatalf("DeferredCount = %d, want 2", facts.DeferredCount)
	}
	// Most-inactive-first ordering ties on 50 days, broken by number: #1 then #7.
	got1 := facts.DeferredIssues[0]
	if got1.Number != 1 {
		t.Fatalf("first deferred = #%d, want #1", got1.Number)
	}
	wantRefs := []int{10, 11}
	if len(got1.BodyRefs) != len(wantRefs) || got1.BodyRefs[0] != 10 || got1.BodyRefs[1] != 11 {
		t.Errorf("issue 1 BodyRefs = %v, want %v (deduped, sorted, PR + self excluded)", got1.BodyRefs, wantRefs)
	}
	got7 := facts.DeferredIssues[1]
	if got7.BodyRefs == nil {
		t.Error("issue 7 BodyRefs = nil, want non-nil empty slice (self-only, serializes as [])")
	}
	if len(got7.BodyRefs) != 0 {
		t.Errorf("issue 7 BodyRefs = %v, want empty (only a self-reference)", got7.BodyRefs)
	}
}

// TestReduceDeferredProjectsLabelsTruncated pins that a deferred issue whose label
// list was capped carries LabelsTruncated through to its projected row, so a renderer
// knows its MatchedLabels may be missing a tail label; a non-truncated sibling reads
// false.
func TestReduceDeferredProjectsLabelsTruncated(t *testing.T) {
	capped := labeledIssue(1, 50, "deferred")
	capped.LabelsTruncated = true
	whole := labeledIssue(2, 40, "deferred")

	facts := ReduceDeferred([]github.Issue{capped, whole}, "acme/widgets", 2, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.DeferredCount != 2 {
		t.Fatalf("DeferredCount = %d, want 2", facts.DeferredCount)
	}
	// Most-inactive first: #1 (50) before #2 (40).
	if got := facts.DeferredIssues[0]; got.Number != 1 || !got.LabelsTruncated {
		t.Errorf("issue #%d LabelsTruncated = %v, want #1 true", got.Number, got.LabelsTruncated)
	}
	if got := facts.DeferredIssues[1]; got.Number != 2 || got.LabelsTruncated {
		t.Errorf("issue #%d LabelsTruncated = %v, want #2 false", got.Number, got.LabelsTruncated)
	}
}

// TestReduceDeferredCarriesCrossRepoBlockers is the same parity in the other
// direction: a parked issue gated only from another repository reports blocked and
// names that blocker, rather than reading as a parked issue nothing holds up. The
// non-nil assertion is the serialization contract every edge field here carries.
func TestReduceDeferredCarriesCrossRepoBlockers(t *testing.T) {
	gated := labeledIssue(1, 50, "deferred")
	gated.BlockedByExternal = []github.ExternalDependencyRef{
		{Repo: "other/repo", Number: 8, Open: true},
	}
	clear := labeledIssue(2, 40, "deferred")

	facts := ReduceDeferred([]github.Issue{gated, clear}, "acme/widgets", 2, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if len(facts.DeferredIssues) != 2 {
		t.Fatalf("DeferredIssues = %d, want 2", len(facts.DeferredIssues))
	}
	di := facts.DeferredIssues[0]
	if di.Number != 1 {
		t.Fatalf("DeferredIssues[0] = #%d, want #1 (most inactive first)", di.Number)
	}
	want := reduce.ExternalRef{Repo: "other/repo", Number: 8}
	if len(di.BlockedByExternal) != 1 || di.BlockedByExternal[0] != want {
		t.Errorf("BlockedByExternal = %v, want [%v]", di.BlockedByExternal, want)
	}
	if di.Readiness != reduce.VerdictBlocked {
		t.Errorf("Readiness = %q, want %q", di.Readiness, reduce.VerdictBlocked)
	}
	if facts.DeferredIssues[1].BlockedByExternal == nil {
		t.Error("BlockedByExternal = nil on the unblocked issue, want non-nil empty slice (serializes [])")
	}
}

// TestReduceDeferredCarriesSeamCompanions pins sibling parity: this block projects
// the same native edge fields the dependencies block does, so it carries their seam
// companions too. Without them the dependencies block can report an issue provisional
// while this one shows the same issue's empty edge list as if it were complete.
func TestReduceDeferredCarriesSeamCompanions(t *testing.T) {
	unread := labeledIssue(1, 50, "deferred")
	unread.BlockedByState = github.SeamUnavailable
	unread.SubIssueGapState = github.SeamNotApplicable

	facts := ReduceDeferred([]github.Issue{unread}, "acme/widgets", 1, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if len(facts.DeferredIssues) != 1 {
		t.Fatalf("DeferredIssues = %d, want 1", len(facts.DeferredIssues))
	}
	di := facts.DeferredIssues[0]
	if di.BlockedByState != github.SeamUnavailable {
		t.Errorf("BlockedByState = %v, want unavailable (an empty edge list alone proves nothing)", di.BlockedByState)
	}
	if di.SubIssueGapState != github.SeamNotApplicable {
		t.Errorf("SubIssueGapState = %v, want notApplicable", di.SubIssueGapState)
	}
}

func TestReduceDeferredExactOpenCountAndFetchTruncation(t *testing.T) {
	issues := []github.Issue{labeledIssue(1, 100, "deferred"), labeledIssue(2, 90, "deferred")}
	facts := ReduceDeferred(issues, "acme/widgets", 500, []string{"deferred"}, DeferredMostInactive, 20, github.Capabilities{}, now)
	if facts.OpenIssueCount != 500 {
		t.Errorf("OpenIssueCount = %d, want 500 (exact, from totalOpen)", facts.OpenIssueCount)
	}
	if facts.FetchedCount != 2 {
		t.Errorf("FetchedCount = %d, want 2", facts.FetchedCount)
	}
	if !facts.FetchTruncated {
		t.Error("FetchTruncated = false, want true (2 fetched of 500)")
	}
}

// TestReduceDeferredAppliesCapabilitiesItself is the deferred block's half of the
// same contract the recommendation reduction keeps: it reconciles the per-issue seam
// states against what the repository carries rather than trusting a caller to have
// done it. Readiness rests on those states, so a direct caller passing unreconciled
// issues would otherwise get a deferred issue reported unconfirmable on a repository
// where the verdict is in fact complete.
func TestReduceDeferredAppliesCapabilitiesItself(t *testing.T) {
	unreconciled := labeledIssue(1, 100, "deferred")
	unreconciled.SubIssueGapState = github.SeamUnavailable

	facts := ReduceDeferred([]github.Issue{unreconciled}, "acme/widgets", 1, []string{"deferred"}, DeferredMostInactive, 20,
		github.Capabilities{NoSubIssueHierarchy: true}, now)

	if len(facts.DeferredIssues) != 1 {
		t.Fatalf("deferred issues = %d, want 1", len(facts.DeferredIssues))
	}
	d := facts.DeferredIssues[0]
	if d.SubIssueGapState != github.SeamNotApplicable {
		t.Errorf("SubIssueGapState = %v, want notApplicable (the repository carries no hierarchy)", d.SubIssueGapState)
	}
	if d.Readiness != reduce.VerdictReady {
		t.Errorf("Readiness = %q, want %q — an uncarried relationship withholds nothing", d.Readiness, reduce.VerdictReady)
	}
}
