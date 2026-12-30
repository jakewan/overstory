package summary

import (
	"reflect"
	"slices"
	"testing"

	"github.com/jakewan/overstory/internal/github"
	"github.com/jakewan/overstory/internal/reduce"
)

// TestReduceRecommendationsAnnotatesAndPreSorts pins the per-issue annotations
// (bug, milestone, age, inactivity) and the neutral pre-ordering — bugs first,
// then oldest — that keeps the likeliest candidates when the list caps.
func TestReduceRecommendationsAnnotatesAndPreSorts(t *testing.T) {
	issues := []github.Issue{
		mkIssue(1, 10, 2, nil, msRef(7, "Round 5")), // not a bug, milestoned
		mkIssue(2, 5, 1, []string{"bug"}, nil),      // bug, newer
		mkIssue(3, 50, 1, []string{"bug"}, nil),     // bug, older
	}
	facts := ReduceRecommendations(issues, "acme/widgets", 3, []string{"bug"}, 20, github.Capabilities{}, now)
	if len(facts.Candidates) != 3 {
		t.Fatalf("candidates = %d, want 3", len(facts.Candidates))
	}
	// Bugs first (3 then 2, older bug first), then the non-bug (1).
	if facts.Candidates[0].Number != 3 || facts.Candidates[1].Number != 2 || facts.Candidates[2].Number != 1 {
		t.Errorf("order = [%d %d %d], want [3 2 1] (bugs first, oldest first)",
			facts.Candidates[0].Number, facts.Candidates[1].Number, facts.Candidates[2].Number)
	}
	bug := facts.Candidates[0]
	if !bug.IsBug || bug.Milestone != nil {
		t.Errorf("candidate 3 = %+v, want IsBug true / no milestone", bug)
	}
	milestoned := facts.Candidates[2]
	if milestoned.IsBug || milestoned.Milestone == nil || *milestoned.Milestone != "Round 5" {
		t.Errorf("candidate 1 = %+v, want not-bug with milestone Round 5", milestoned)
	}
}

// TestReduceRecommendationsBodyRefsSplitsForeignReferences pins the orientation
// read's half of the split: a candidate's reference into another repository is not
// a local citation, which a caller would otherwise resolve against the open-issue
// set as whichever local issue shares its number.
func TestReduceRecommendationsBodyRefsSplitsForeignReferences(t *testing.T) {
	candidate := mkIssue(1, 10, 2, nil, nil)
	candidate.BodyText = "Found via other/lib#87650; see #2."

	facts := ReduceRecommendations([]github.Issue{candidate}, "acme/widgets", 1, nil, 20, github.Capabilities{}, now)
	got := facts.Candidates[0]
	if !reflect.DeepEqual(got.BodyRefs, []int{2}) {
		t.Errorf("BodyRefs = %v, want [2]", got.BodyRefs)
	}
	want := []reduce.ForeignRef{{Repo: "other/lib", Number: 87650}}
	if !reflect.DeepEqual(got.BodyRefsExternal, want) {
		t.Errorf("BodyRefsExternal = %+v, want %+v", got.BodyRefsExternal, want)
	}
}

// TestReduceRecommendationsBodyRefs pins the body-citation signal: each candidate
// carries the distinct #N references parsed from its body (the rendered plaintext
// bodyText), PR references and the issue's own number excluded. Self-exclusion is
// checked both alongside real refs and alone (where it empties the slice, which
// must stay non-nil to serialize as []).
func TestReduceRecommendationsBodyRefs(t *testing.T) {
	withRefs := mkIssue(1, 10, 2, nil, nil)
	// Plaintext body: a duplicate ref, a PR reference, and a self-reference.
	withRefs.BodyText = "Blocked by #10 and #11. Also tracks #10. Self ref #1. Needs PR #99 first."
	selfOnly := mkIssue(7, 5, 1, nil, nil)
	selfOnly.BodyText = "Depends on #7 only."

	facts := ReduceRecommendations([]github.Issue{withRefs, selfOnly}, "acme/widgets", 2, nil, 20, github.Capabilities{}, now)

	// The neutral pre-sort (bugs/oldest/number) reorders candidates, so select by
	// issue number rather than slice index.
	byNumber := make(map[int]RecommendationCandidate, len(facts.Candidates))
	for _, c := range facts.Candidates {
		byNumber[c.Number] = c
	}

	got1, ok := byNumber[1]
	if !ok {
		t.Fatal("candidate #1 missing")
	}
	wantRefs := []int{10, 11}
	if len(got1.BodyRefs) != len(wantRefs) || got1.BodyRefs[0] != 10 || got1.BodyRefs[1] != 11 {
		t.Errorf("candidate 1 BodyRefs = %v, want %v (deduped, sorted, PR + self excluded)", got1.BodyRefs, wantRefs)
	}
	got7, ok := byNumber[7]
	if !ok {
		t.Fatal("candidate #7 missing")
	}
	if got7.BodyRefs == nil {
		t.Error("candidate 7 BodyRefs = nil, want non-nil empty slice (self-only, serializes as [])")
	}
	if len(got7.BodyRefs) != 0 {
		t.Errorf("candidate 7 BodyRefs = %v, want empty (only a self-reference)", got7.BodyRefs)
	}
}

// blk builds open native dependency edges to the given issue numbers, for the
// blocking/blocked-by direction a test needs to exercise.
func blk(nums ...int) []github.DependencyRef {
	edges := make([]github.DependencyRef, len(nums))
	for i, n := range nums {
		edges[i] = github.DependencyRef{Number: n, Open: true}
	}
	return edges
}

// byNum indexes candidates by issue number so a test reads a specific candidate
// regardless of the neutral pre-sort's ordering.
func byNum(cands []RecommendationCandidate) map[int]RecommendationCandidate {
	m := make(map[int]RecommendationCandidate, len(cands))
	for _, c := range cands {
		m[c.Number] = c
	}
	return m
}

// TestReduceRecommendationsGatesPrioritized pins the join (#97): a candidate's
// gatesPrioritized is the subset of its open blocking edges whose target is
// milestoned or bug-labeled within the fetched window — the "which prioritized
// work this candidate blocks" signal a caller cannot derive itself (the target
// may be past the list cap, and openIssueSet carries no milestone/label). The
// signal is emitted regardless of the candidate's own readiness.
func TestReduceRecommendationsGatesPrioritized(t *testing.T) {
	// Fetched targets: 50 milestoned, 51 bug-labeled, 52 plain (not prioritized).
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	b := mkIssue(51, 20, 1, []string{"bug"}, nil)
	n := mkIssue(52, 20, 1, nil, nil)
	// A ready candidate gating all three plus a closed issue.
	ready := mkIssue(10, 30, 1, nil, nil)
	ready.Blocking = []github.DependencyRef{{Number: 50, Open: true}, {Number: 51, Open: true}, {Number: 52, Open: true}, {Number: 53, Open: false}}
	// A blocked candidate still reports what it gates.
	blocked := mkIssue(20, 30, 1, nil, nil)
	blocked.Blocking = blk(50)
	blocked.BlockedBy = blk(99)

	facts := ReduceRecommendations([]github.Issue{p, b, n, ready, blocked}, "acme/widgets", 5, []string{"bug"}, 20, github.Capabilities{}, now)
	got := byNum(facts.Candidates)

	if g := got[10].GatesPrioritized; len(g) != 2 || g[0] != 50 || g[1] != 51 {
		t.Errorf("candidate 10 GatesPrioritized = %v, want [50 51] (milestoned + bug; plain #52 and closed #53 excluded)", g)
	}
	if g := got[20].GatesPrioritized; len(g) != 1 || g[0] != 50 {
		t.Errorf("candidate 20 GatesPrioritized = %v, want [50] (emitted despite being blocked)", g)
	}
	// A candidate gating only non-prioritized work reports an empty, non-nil slice.
	if g := got[52].GatesPrioritized; g == nil {
		t.Error("candidate 52 GatesPrioritized = nil, want non-nil empty slice (serializes as [])")
	} else if len(g) != 0 {
		t.Errorf("candidate 52 GatesPrioritized = %v, want empty", g)
	}
}

// TestReduceRecommendationsReservesNewestHighLeverageGate pins Finding 1: when the
// eligible gate band exceeds the cap, the reserve keeps the highest-leverage /
// newest ready gate, not the oldest — so a freshly-filed blocker of prioritized
// work survives the cap rather than being evicted by an oldest-first sort.
func TestReduceRecommendationsReservesNewestHighLeverageGate(t *testing.T) {
	// Three milestoned targets so leverage can differ.
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	q := mkIssue(51, 20, 1, nil, msRef(7, "M"))
	s := mkIssue(52, 20, 1, nil, msRef(7, "M"))
	// Newest gate, highest leverage (gates all three).
	newHigh := mkIssue(12, 1, 1, nil, nil)
	newHigh.Blocking = blk(50, 51, 52)
	// Older gates, single leverage.
	oldMid := mkIssue(11, 50, 1, nil, nil)
	oldMid.Blocking = blk(50)
	oldOld := mkIssue(10, 100, 1, nil, nil)
	oldOld.Blocking = blk(50)

	// limit 2 → reserve = min(5, 2/2) = 1 slot, which must go to the newest/highest.
	facts := ReduceRecommendations([]github.Issue{p, q, s, newHigh, oldMid, oldOld}, "acme/widgets", 6, []string{"bug"}, 2, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[12]; !ok {
		t.Error("candidate 12 (newest, highest-leverage gate) absent — evicted by oldest-first (Finding 1)")
	}
	if _, ok := got[11]; ok {
		t.Error("candidate 11 (older, lower-leverage gate) present — should lose the single reserve slot to #12")
	}
}

// TestReduceRecommendationsReserveLeadsUncappedList pins that the reserve leads the
// list even when nothing is capped here, since a response size bound cuts further from
// the end, and that the remaining candidates keep the neutral pre-sort.
func TestReduceRecommendationsReserveLeadsUncappedList(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	bug := mkIssue(5, 5, 1, []string{"bug"}, nil)
	old := mkIssue(6, 90, 1, nil, nil)
	gate := mkIssue(12, 1, 1, nil, nil)
	gate.Blocking = blk(50)

	for _, limit := range []int{20, -1} {
		facts := ReduceRecommendations([]github.Issue{p, bug, old, gate}, "acme/widgets", 4, []string{"bug"}, limit, github.Capabilities{}, now)
		if facts.ListTruncated {
			t.Errorf("limit %d: ListTruncated = true, want false for an uncapped list", limit)
		}
		got := make([]int, 0, len(facts.Candidates))
		for _, c := range facts.Candidates {
			got = append(got, c.Number)
		}
		if want := []int{12, 5, 6, 50}; !slices.Equal(got, want) {
			t.Errorf("limit %d: order = %v, want %v", limit, got, want)
		}
	}
}

// TestReduceRecommendationsReserveTieBreakPrefersNewest pins that when two ready
// gates tie on both leverage and age, the reserve seats the newer (higher-numbered)
// one — a same-day-filed fresh blocker should win the scarce slot, not lose it to an
// older sibling.
func TestReduceRecommendationsReserveTieBreakPrefersNewest(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	// Two gates, same leverage (both gate P) and same age.
	older := mkIssue(11, 1, 1, nil, nil)
	older.Blocking = blk(50)
	newer := mkIssue(12, 1, 1, nil, nil)
	newer.Blocking = blk(50)
	// Oldest filler takes the non-reserve slot, so absence proves the reserve, not the fill.
	filler := mkIssue(60, 100, 1, nil, nil)

	// limit 2 → reserve 1, which must seat the newer (higher-numbered) gate on the tie.
	facts := ReduceRecommendations([]github.Issue{p, older, newer, filler}, "acme/widgets", 4, []string{"bug"}, 2, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[12]; !ok {
		t.Error("candidate 12 (newer, tied gate) absent — the reserve seated the older sibling")
	}
	if _, ok := got[11]; ok {
		t.Error("candidate 11 (older, tied gate) present — it should lose the tie to the newer #12")
	}
}

// TestReduceRecommendationsReserveDoesNotStarveBugs pins Finding 2: an over-cap
// gate band cannot push every bug out of the candidate list — the reserve is
// bounded so the normal bugs-first pre-sort keeps at least half the slots.
func TestReduceRecommendationsReserveDoesNotStarveBugs(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	bug := mkIssue(5, 5, 1, []string{"bug"}, nil)
	gates := []github.Issue{}
	for _, num := range []int{10, 11, 12, 13} {
		g := mkIssue(num, num, 1, nil, nil) // ages 10..13 so all are ready gates
		g.Blocking = blk(50)
		gates = append(gates, g)
	}
	issues := append([]github.Issue{p, bug}, gates...)

	// limit 3 → reserve = min(5, 3/2) = 1, leaving 2 slots for the bugs-first fill.
	facts := ReduceRecommendations(issues, "acme/widgets", len(issues), []string{"bug"}, 3, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[5]; !ok {
		t.Error("bug #5 absent — an over-cap gate band starved the bug band (Finding 2)")
	}
}

// TestReduceRecommendationsBlockedGateNotReserved pins that readiness is
// load-bearing: an itself-blocked gate of prioritized work is not promoted into
// the reserve (it is not actionable now and would surface transitively through its
// own gate root).
func TestReduceRecommendationsBlockedGateNotReserved(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	// Ready gate, older.
	readyGate := mkIssue(12, 100, 1, nil, nil)
	readyGate.Blocking = blk(50)
	// Blocked gate, newest — would win the reserve on leverage/recency if readiness
	// were ignored.
	blockedGate := mkIssue(11, 1, 1, nil, nil)
	blockedGate.Blocking = blk(50)
	blockedGate.BlockedBy = blk(99)
	// Oldest filler to take the non-reserve slot.
	filler := mkIssue(60, 200, 1, nil, nil)

	// limit 2 → reserve 1 goes to the ready gate; fill takes the oldest (filler).
	facts := ReduceRecommendations([]github.Issue{p, readyGate, blockedGate, filler}, "acme/widgets", 4, []string{"bug"}, 2, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[12]; !ok {
		t.Error("ready gate #12 absent — readiness-eligible gate lost the reserve")
	}
	if _, ok := got[11]; ok {
		t.Error("blocked gate #11 present — a non-ready gate must not take the reserve slot")
	}
}

// TestReduceRecommendationsUnreadableSeamGateNotReserved mirrors the blocked-gate
// case for an unreadable seam: a gate whose blocked-by seam the backend could not
// read is not confirmed ready, so it must not take a reserved slot ahead of a gate
// that is. The reserve is the only place readiness is load-bearing here — the verdict
// itself comes from dependency.Reduce, which both tools share.
func TestReduceRecommendationsUnreadableSeamGateNotReserved(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	readyGate := mkIssue(12, 100, 1, nil, nil)
	readyGate.Blocking = blk(50)
	// Presents no blocker, but the seam was never read — newest, so it would win the
	// reserve on leverage and recency if the seam state were ignored.
	unreadGate := mkIssue(11, 1, 1, nil, nil)
	unreadGate.Blocking = blk(50)
	unreadGate.BlockedByState = github.SeamUnavailable
	filler := mkIssue(60, 200, 1, nil, nil)

	facts := ReduceRecommendations([]github.Issue{p, readyGate, unreadGate, filler}, "acme/widgets", 4, []string{"bug"}, 2, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[12]; !ok {
		t.Error("ready gate #12 absent — readiness-eligible gate lost the reserve")
	}
	if _, ok := got[11]; ok {
		t.Error("unreadable-seam gate #11 present — an unconfirmed gate must not take the reserve slot")
	}
}

// TestReduceRecommendationsUnrecognizedSeamStateFailsSafe: the reserve must apply the
// same fail-safe the dependency reduction does. Enumerating only the known unsafe
// state would let a state added later slip through here while the verdict side calls
// it provisional — the two disagreeing about the same candidate, by the one route the
// fail-safe exists for.
func TestReduceRecommendationsUnrecognizedSeamStateFailsSafe(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	readyGate := mkIssue(12, 100, 1, nil, nil)
	readyGate.Blocking = blk(50)
	futureState := mkIssue(11, 1, 1, nil, nil)
	futureState.Blocking = blk(50)
	futureState.BlockedByState = github.SeamState("someLaterState")
	filler := mkIssue(60, 200, 1, nil, nil)

	facts := ReduceRecommendations([]github.Issue{p, readyGate, futureState, filler}, "acme/widgets", 4, []string{"bug"}, 2, github.Capabilities{}, now)
	got := byNum(facts.Candidates)
	if _, ok := got[12]; !ok {
		t.Error("ready gate #12 absent — a confirmed gate lost the reserve to an unconfirmed one")
	}
	if _, ok := got[11]; ok {
		t.Error("unrecognized-seam-state gate #11 took the reserve; an unknown state must fail safe")
	}
}

// TestReduceRecommendationsUncarriedGapDoesNotDisqualifyGate: where the forge has no
// sub-issue hierarchy, the dependency reduction ignores the gap entirely, so the
// reserve has to ignore it too. Checking it unconditionally makes the two disagree
// about the same candidate — ready in the verdict, disqualified from the reserve —
// on stale or unmeaning counts a backend without the relationship may still carry.
func TestReduceRecommendationsUncarriedGapDoesNotDisqualifyGate(t *testing.T) {
	p := mkIssue(50, 20, 1, nil, msRef(7, "M"))
	// Newest, so the reserve is the only thing that can keep it past the cap — the
	// same isolation the blocked-gate case above relies on. No sub-issue hierarchy
	// here, but the counts are non-zero: the shape ApplyCapabilities leaves behind,
	// since it rewrites the state and not the counts.
	uncarried := mkIssue(12, 1, 1, nil, nil)
	uncarried.Blocking = blk(50)
	uncarried.SubIssueGapState = github.SeamNotApplicable
	uncarried.SubIssuesTotal, uncarried.SubIssuesCompleted = 3, 1
	filler := mkIssue(60, 200, 1, nil, nil)

	facts := ReduceRecommendations([]github.Issue{p, uncarried, filler}, "acme/widgets", 3, []string{"bug"}, 2, github.Capabilities{}, now)
	if _, ok := byNum(facts.Candidates)[12]; !ok {
		t.Error("gate #12 absent — a gap the forge cannot carry must not disqualify it from the reserve, since dependency.Reduce counts the same issue ready")
	}
}

// TestReduceRecommendationsCarriesSeamCompanions pins sibling parity: the candidate
// projects the same source fields the dependencies block does, so it carries their
// seam companions too. Without them one response can report an issue provisional in
// one block and blocker-free in another.
func TestReduceRecommendationsCarriesSeamCompanions(t *testing.T) {
	unread := mkIssue(1, 10, 1, nil, nil)
	unread.BlockedByState = github.SeamUnavailable
	unread.SubIssueGapState = github.SeamNotApplicable

	facts := ReduceRecommendations([]github.Issue{unread}, "acme/widgets", 1, []string{"bug"}, 20, github.Capabilities{}, now)
	if len(facts.Candidates) != 1 {
		t.Fatalf("Candidates = %d, want 1", len(facts.Candidates))
	}
	c := facts.Candidates[0]
	if c.BlockedByState != github.SeamUnavailable {
		t.Errorf("BlockedByState = %v, want unavailable (an empty edge list alone proves nothing)", c.BlockedByState)
	}
	if c.SubIssueGapState != github.SeamNotApplicable {
		t.Errorf("SubIssueGapState = %v, want notApplicable", c.SubIssueGapState)
	}
}

// TestReduceRecommendationsExactCountAndCap pins OpenIssueCount exactness under
// fetch truncation and the list cap flag.
func TestReduceRecommendationsExactCountAndCap(t *testing.T) {
	issues := []github.Issue{
		mkIssue(1, 1, 1, nil, nil), mkIssue(2, 2, 1, nil, nil), mkIssue(3, 3, 1, nil, nil),
	}
	facts := ReduceRecommendations(issues, "acme/widgets", 90, nil, 2, github.Capabilities{}, now)
	if facts.OpenIssueCount != 90 || !facts.FetchTruncated {
		t.Errorf("OpenIssueCount=%d FetchTruncated=%v, want 90/true", facts.OpenIssueCount, facts.FetchTruncated)
	}
	if len(facts.Candidates) != 2 || !facts.ListTruncated {
		t.Errorf("listed=%d truncated=%v, want 2/true", len(facts.Candidates), facts.ListTruncated)
	}
}

// TestReduceRecommendationsAppliesCapabilitiesItself pins that this reduction
// reconciles the per-issue seam states against what the repository carries rather
// than trusting a caller to have done it. The handler does apply them, so this is
// about a direct caller: readiness rests on those states, and an issue arriving with
// an unread seam on a repository that carries no such relationship would otherwise be
// reported unconfirmable when the verdict is in fact complete.
func TestReduceRecommendationsAppliesCapabilitiesItself(t *testing.T) {
	unreconciled := mkIssue(1, 10, 1, nil, nil)
	unreconciled.SubIssueGapState = github.SeamUnavailable

	facts := ReduceRecommendations([]github.Issue{unreconciled}, "acme/widgets", 1, nil, 20,
		github.Capabilities{NoSubIssueHierarchy: true}, now)

	if len(facts.Candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(facts.Candidates))
	}
	c := facts.Candidates[0]
	if c.SubIssueGapState != github.SeamNotApplicable {
		t.Errorf("SubIssueGapState = %v, want notApplicable (the repository carries no hierarchy)", c.SubIssueGapState)
	}
	if c.Readiness != reduce.VerdictReady {
		t.Errorf("Readiness = %q, want %q — an uncarried relationship withholds nothing", c.Readiness, reduce.VerdictReady)
	}
}

// TestReduceRecommendationsAlwaysProjectsAVerdict pins the field's presence on the Go
// side, where the empty string is observable. Verdict's MarshalJSON rewrites "" to
// provisional so a dropped field never reaches the wire as an empty verdict, which
// also means no assertion against a decoded response can catch the drop — the
// serialization has already covered it. This is the assertion that can.
func TestReduceRecommendationsAlwaysProjectsAVerdict(t *testing.T) {
	issues := []github.Issue{
		mkIssue(1, 10, 1, nil, nil),
		mkIssue(2, 10, 1, nil, nil),
		mkIssue(3, 10, 1, nil, nil),
	}
	issues[1].BlockedBy = blk(1)
	issues[2].BlockedByTruncated = true

	facts := ReduceRecommendations(issues, "acme/widgets", 3, nil, 20, github.Capabilities{}, now)
	if len(facts.Candidates) != 3 {
		t.Fatalf("candidates = %d, want 3", len(facts.Candidates))
	}
	want := map[int]reduce.Verdict{
		1: reduce.VerdictReady,
		2: reduce.VerdictBlocked,
		3: reduce.VerdictProvisional,
	}
	for _, c := range facts.Candidates {
		if c.Readiness == "" {
			t.Errorf("candidate #%d carries no readiness; every candidate has a verdict", c.Number)
			continue
		}
		if c.Readiness != want[c.Number] {
			t.Errorf("candidate #%d Readiness = %q, want %q", c.Number, c.Readiness, want[c.Number])
		}
	}
}
