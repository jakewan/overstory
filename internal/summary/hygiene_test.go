package summary

import (
	"testing"

	"github.com/jakewan/overstory/internal/github"
	"github.com/jakewan/overstory/internal/reduce"
)

func hygieneParams() HygieneParams {
	return HygieneParams{
		AreaPrefixes:        []reduce.PrefixRule{{Prefix: "area", Delimiter: "/"}},
		DeferredLabels:      []string{"deferred"},
		UnmilestonedAgeDays: 30,
		StaleThresholdDays:  30,
		ContextBodyLength:   1, // a deferred issue needs a non-empty body to have "context"
	}
}

// TestReduceHygieneSignalPredicates pins each hygiene signal against a
// crafted issue set, so the exact predicate boundaries are locked.
func TestReduceHygieneSignalPredicates(t *testing.T) {
	deferredEmpty := mkIssue(4, 1, 1, []string{"area/net", "deferred"}, msRef(1, "m"))
	deferredEmpty.BodyText = "   " // whitespace-only → below context length
	deferredWithCtx := mkIssue(5, 1, 1, []string{"area/net", "deferred"}, msRef(1, "m"))
	deferredWithCtx.BodyText = "real explanation of why this is parked"

	issues := []github.Issue{
		mkIssue(1, 1, 1, []string{"bug"}, msRef(1, "m")),       // missing area (no area label)
		mkIssue(2, 40, 1, []string{"area/net"}, nil),           // unmilestoned + aged (age 40 >= 30)
		mkIssue(3, 1, 40, []string{"area/net"}, msRef(1, "m")), // stale (inactive 40 >= 30)
		deferredEmpty,   // deferred-without-context
		deferredWithCtx, // deferred WITH context — not flagged
	}
	facts := ReduceHygiene(issues, 5, hygieneParams(), 20, now)

	if facts.MissingArea.Count != 1 || facts.MissingArea.Issues[0].Number != 1 {
		t.Errorf("missingArea = %+v, want [issue 1]", facts.MissingArea)
	}
	if facts.UnmilestonedAged.Count != 1 || facts.UnmilestonedAged.Issues[0].Number != 2 {
		t.Errorf("unmilestonedAged = %+v, want [issue 2]", facts.UnmilestonedAged)
	}
	if facts.Stale.Count != 1 || facts.Stale.Issues[0].Number != 3 {
		t.Errorf("stale = %+v, want [issue 3]", facts.Stale)
	}
	if facts.DeferredWithoutContext.Count != 1 || facts.DeferredWithoutContext.Issues[0].Number != 4 {
		t.Errorf("deferredWithoutContext = %+v, want [issue 4] (issue 5 has a body)", facts.DeferredWithoutContext)
	}
}

// TestReduceHygieneStaleExcludesDeferred pins that the stale signal means
// neglected, not merely inactive: a deferred-and-inactive issue is parked by
// design, so it stays out of stale while still surfacing under its deferred
// signal. This keeps the orientation read consistent with the grooming read.
func TestReduceHygieneStaleExcludesDeferred(t *testing.T) {
	deferredStale := mkIssue(2, 1, 40, []string{"area/net", "deferred"}, msRef(1, "m"))
	deferredStale.BodyText = "" // empty body → also a deferred-without-context signal
	issues := []github.Issue{
		mkIssue(1, 1, 40, []string{"area/net"}, msRef(1, "m")), // plain stale
		deferredStale, // deferred + inactive → excluded from stale
	}
	facts := ReduceHygiene(issues, 2, hygieneParams(), 20, now)

	if facts.Stale.Count != 1 || facts.Stale.Issues[0].Number != 1 {
		t.Errorf("stale = %+v, want only [issue 1] (deferred issue 2 excluded)", facts.Stale)
	}
	// The parked-but-cold cue is preserved on its own signal.
	if facts.DeferredWithoutContext.Count != 1 || facts.DeferredWithoutContext.Issues[0].Number != 2 {
		t.Errorf("deferredWithoutContext = %+v, want [issue 2]", facts.DeferredWithoutContext)
	}
}

// TestReduceHygieneFreshUnmilestonedNotFlagged pins the age boundary: a young
// unmilestoned issue is normal in-flight work, not a hygiene signal.
func TestReduceHygieneFreshUnmilestonedNotFlagged(t *testing.T) {
	issues := []github.Issue{
		mkIssue(1, 29, 1, []string{"area/net"}, nil), // age 29 < 30 → not aged
	}
	facts := ReduceHygiene(issues, 1, hygieneParams(), 20, now)
	if facts.UnmilestonedAged.Count != 0 {
		t.Errorf("unmilestonedAged = %d, want 0 (age 29 below the 30-day bar)", facts.UnmilestonedAged.Count)
	}
}

// TestReduceHygieneCountUncappedListCapped pins the count-vs-list contract on a
// signal: the count is the full total even when the list is capped.
func TestReduceHygieneCountUncappedListCapped(t *testing.T) {
	issues := []github.Issue{
		mkIssue(1, 1, 40, nil, msRef(1, "m")),
		mkIssue(2, 1, 41, nil, msRef(1, "m")),
		mkIssue(3, 1, 42, nil, msRef(1, "m")),
	}
	// All three are stale and area-missing; cap the list at 1.
	facts := ReduceHygiene(issues, 3, hygieneParams(), 1, now)
	if facts.Stale.Count != 3 {
		t.Errorf("stale count = %d, want 3 (uncapped)", facts.Stale.Count)
	}
	if len(facts.Stale.Issues) != 1 || !facts.Stale.ListTruncated {
		t.Errorf("stale list = %d truncated=%v, want 1/true", len(facts.Stale.Issues), facts.Stale.ListTruncated)
	}
}

// TestReduceHygieneEmptyListsNonNil pins that a signal with nothing flagged
// serializes its list as [] rather than null.
func TestReduceHygieneEmptyListsNonNil(t *testing.T) {
	facts := ReduceHygiene(nil, 0, hygieneParams(), 20, now)
	for name, signal := range map[string]HygieneSignal{
		"missingArea":            facts.MissingArea,
		"unmilestonedAged":       facts.UnmilestonedAged,
		"stale":                  facts.Stale,
		"deferredWithoutContext": facts.DeferredWithoutContext,
	} {
		if signal.Issues == nil {
			t.Errorf("%s issues = nil, want non-nil empty slice (serializes [] not null)", name)
		}
	}
}

// TestReduceHygieneAreaLabelsObserved pins the observation that tells a caller
// whether the missing-area count is a defect list or a statement that the
// repository classifies nothing by area. The signal itself is never conditional:
// the count and list are reported identically in every case, so the reduction
// publishes a fact rather than making the caller's presentation decision for it.
func TestReduceHygieneAreaLabelsObserved(t *testing.T) {
	for _, tc := range []struct {
		name         string
		issues       []github.Issue
		totalOpen    int
		wantObserved bool
		wantMissing  int
	}{
		{
			name:        "no issue carries an area label",
			issues:      []github.Issue{mkIssue(1, 1, 1, nil, nil), mkIssue(2, 1, 1, []string{"bug"}, nil)},
			totalOpen:   2,
			wantMissing: 2,
		},
		{
			name:         "one issue carries an area label",
			issues:       []github.Issue{mkIssue(1, 1, 1, nil, nil), mkIssue(2, 1, 1, []string{"area/net"}, nil)},
			totalOpen:    2,
			wantObserved: true,
			wantMissing:  1,
		},
		{
			// Nothing was observed because there was nothing to observe. A caller must
			// not read this as a claim about the repository's conventions.
			name:      "empty window observes nothing",
			issues:    nil,
			totalOpen: 0,
		},
		{
			// The window is ordered least-recently-active-first, so a recently adopted
			// convention's labels sit in the dropped tail. FetchTruncated qualifies the
			// observation, but nothing is conditional on it: the signal still reports in
			// full, because withholding it would decide for the caller on partial data.
			name:        "truncated window still reports the signal",
			issues:      []github.Issue{mkIssue(1, 1, 1, nil, nil)},
			totalOpen:   50,
			wantMissing: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := ReduceHygiene(tc.issues, tc.totalOpen, hygieneParams(), 20, now)
			if facts.AreaLabelsObserved != tc.wantObserved {
				t.Errorf("AreaLabelsObserved = %v, want %v", facts.AreaLabelsObserved, tc.wantObserved)
			}
			if facts.MissingArea.Count != tc.wantMissing {
				t.Errorf("missingArea count = %d, want %d (the signal is never withheld)", facts.MissingArea.Count, tc.wantMissing)
			}
			// Derived from the fixture rather than hand-specified, so the truncated case
			// cannot quietly decay into a duplicate of the complete one.
			if want := tc.totalOpen > len(tc.issues); facts.FetchTruncated != want {
				t.Errorf("FetchTruncated = %v, want %v", facts.FetchTruncated, want)
			}
		})
	}
}

// TestReduceHygieneCountsLabelTruncation pins the block-level seam that floors
// every label-driven signal here, not just the area observation: an issue whose
// own label list was capped may carry an area or deferred label in the dropped
// tail, so its missing-area, stale, and deferred readings are all provisional.
// The count is over the fetched window and is normally zero.
func TestReduceHygieneCountsLabelTruncation(t *testing.T) {
	capped := mkIssue(1, 1, 1, []string{"bug"}, nil)
	capped.LabelsTruncated = true
	issues := []github.Issue{
		capped,
		mkIssue(2, 1, 1, []string{"area/net"}, nil), // labels complete
	}
	facts := ReduceHygiene(issues, 2, hygieneParams(), 20, now)

	if facts.LabelTruncatedCount != 1 {
		t.Errorf("LabelTruncatedCount = %d, want 1 (only issue 1 was capped)", facts.LabelTruncatedCount)
	}
	// The seam is reported, never acted on: issue 1 still counts as missing an area,
	// because the reduction cannot know what the dropped tail held.
	if facts.MissingArea.Count != 1 || facts.MissingArea.Issues[0].Number != 1 {
		t.Errorf("missingArea = %+v, want [issue 1] (truncation floors, it does not exclude)", facts.MissingArea)
	}
	if !facts.AreaLabelsObserved {
		t.Error("AreaLabelsObserved = false, want true (issue 2's area label is intact)")
	}
}
