package summary

import (
	"sort"
	"time"

	"github.com/jakewan/overstory/internal/github"
	"github.com/jakewan/overstory/internal/reduce"
)

// RecommendationFacts is the recommendation-inputs block: the per-issue facts a
// caller ranks "what should I pick up next?" from. The reduction supplies the
// inputs and a neutral pre-ordering; the ranking judgment stays caller-side, so
// this block deliberately makes no recommendation of its own. OpenIssueCount stays
// exact when the window truncates (FetchTruncated); the candidate list is capped
// at the limit (ListTruncated).
type RecommendationFacts struct {
	OpenIssueCount int                       `json:"openIssueCount"`
	FetchedCount   int                       `json:"fetchedCount"`
	FetchTruncated bool                      `json:"fetchTruncated"`
	Limit          int                       `json:"limit"`
	ListTruncated  bool                      `json:"listTruncated"`
	Candidates     []RecommendationCandidate `json:"candidates"`
}

// RecommendationCandidate is one open issue reduced to the facts a caller ranks
// from: whether it is a bug (a configured bug label), its milestone title (nil
// when unmilestoned), its dependency edges and the issues its body cites, its age,
// and its inactivity. No score or rank — the caller owns that.
//
// BodyRefs are the distinct references to this repository's issues parsed from the
// issue body, ascending, with pull-request references and the issue's own number
// excluded — what the body cites, not which way the relationship runs: a body names
// the issues it blocks or split out of it as readily as those that block it, so a
// ref is never a gate. A reference qualified with this repository's own name counts.
// A caller resolves them against the composite's open-issue-set block: a ref present
// there names a live open issue in this repo; but absence is not proof of
// resolution — the ref may be a closed issue, an open PR (PRs share the number
// space), or, on a truncated window, an open issue the fetch missed. It
// is parsed from GitHub's plaintext body (bodyText), which keeps code spans and
// fenced blocks, so a reference quoted as code is parsed too. bodyText keeps only a
// link's text, not its target, so a markdown link is read by what it says:
// `[#5](…/other/repo/issues/5)` reads as local 5, and a link whose text holds no
// reference is not seen at all. These are a heuristic proxy for stated
// cross-references, complementary to the authoritative BlockedBy below. Non-nil
// even when empty, so it serializes as [] rather than null.
//
// BodyRefsExternal are the body's references outside this repository — another
// repository's issue or a fork's (see reduce.ForeignRef) — distinct and ordered by
// qualifier then number. They never resolve against the open-issue set, which is
// this repository's alone, and are a separate field because a foreign number read
// as local names a different issue. They are what the text says rather than
// dependency edges: an entry can be closed, a pull request, or not exist, so it
// never gates. Non-nil even when empty.
//
// BlockedBy are the ascending, distinct numbers of the candidate's still-open
// native GitHub blocked-by edges — the dependency signal recorded on the issue, which
// a caller ranks readiness from. Closed blockers are omitted (they no longer gate), and a PR
// can never appear (the edge is issue-to-issue). Unlike BodyRefs, the open/closed
// state is read straight from the edge, so it needs no open-issue-set resolution and
// carries no "absence is a closed issue or PR" ambiguity. Non-nil even when empty.
// BlockedByExternal is the same signal for blockers in other repositories, each
// qualified by its repository because a bare foreign number would read as a local
// issue. Such a blocker gates the candidate exactly as a local one does, so a caller
// weighing readiness reads the two together.
// BlockedByTruncated is true when the candidate has more native edges than the fetch
// window read — there, an empty BlockedBy is not proof the candidate is ready. It
// bounds both lists, which are projected from one connection.
//
// Blocking is the reverse direction: the ascending, distinct numbers of the
// still-open downstream issues this candidate gates — what picking it up would help
// unblock. Reduced like BlockedBy, mirrored, except that a cross-repository edge is
// dropped rather than carried separately: it lets a caller weigh how
// much downstream work a candidate stands in front of, not just whether the
// candidate is itself ready. It is a gate this issue contributes, not necessarily
// the only one — a downstream issue several issues block stays blocked at least
// until they all close, and longer while it has a sub-issue gap. Non-nil even when empty; BlockingTruncated marks more native blocking
// edges than the fetch window read.
//
// SubIssues are the ascending, distinct numbers of the candidate's still-open
// same-repository child issues — the hierarchy form of the same readiness gate: a
// parent with open children is not startable, however old or quiet it looks, so a
// caller demotes it rather than floating it to the top. Reduced like BlockedBy
// except for the cross-repository case (closed children omitted, never a PR, cross-repository children dropped).
// Non-nil even when empty; SubIssuesTruncated marks more native children than the
// fetch window read.
//
// SubIssuesTotal and SubIssuesCompleted are GitHub's authoritative subIssuesSummary
// counts over *all* children — every repository, never capped — so SubIssuesTotal
// minus SubIssuesCompleted is an upper bound on the open children and may exceed
// len(SubIssues) when children are cross-repository or beyond the window. That gap is
// what exposes a candidate gated entirely by hidden children: an empty SubIssues with
// a positive gap is a hidden gate, not readiness. It is a bound, not an equality (a
// not-planned closure can leave it one high), erring only toward over-reporting the
// gate — so it never reads a gated candidate as ready.
//
// GatesPrioritized is the subset of Blocking whose target issue is milestoned or
// bug-labeled within the fetched window — the prioritized downstream work this
// candidate blocks. It is the join a caller cannot compute itself: the target may
// sit past the list cap, and the open-issue-set block carries only numbers, not each
// issue's milestone or labels. A ready candidate with a non-empty GatesPrioritized is
// a do-first gate root of prioritized work — the most actionable next step toward that
// priority — which is why the reduction reserves such candidates a slot at the
// head of the list, where a cut reaches them last. Non-nil even when empty. Two truncation dimensions floor it,
// not one: BlockingTruncated (the candidate's own blocking edge list was capped) and
// the block-level fetchTruncated (a blocking target outside the fetched window can't
// be classified as prioritized, so it is silently excluded even with the edge fully
// present) — so under fetchTruncated an empty GatesPrioritized is a floor, not a
// confirmed "gates nothing prioritized."
type RecommendationCandidate struct {
	Number             int                  `json:"number"`
	Title              string               `json:"title"`
	URL                string               `json:"url"`
	IsBug              bool                 `json:"isBug"`
	Milestone          *string              `json:"milestone,omitempty"`
	BodyRefs           []int                `json:"bodyRefs"`
	BodyRefsExternal   []reduce.ForeignRef  `json:"bodyRefsExternal"`
	BlockedBy          []int                `json:"blockedBy"`
	BlockedByExternal  []reduce.ExternalRef `json:"blockedByExternal"`
	BlockedByTruncated bool                 `json:"blockedByTruncated"`
	Blocking           []int                `json:"blocking"`
	BlockingTruncated  bool                 `json:"blockingTruncated"`
	GatesPrioritized   []int                `json:"gatesPrioritized"`
	SubIssues          []int                `json:"subIssues"`
	SubIssuesTruncated bool                 `json:"subIssuesTruncated"`
	SubIssuesTotal     int                  `json:"subIssuesTotal"`
	SubIssuesCompleted int                  `json:"subIssuesCompleted"`
	// BlockedByState and SubIssueGapState carry the seam availability of the fields
	// above. This block projects the same source fields as the dependencies block, so
	// it carries their companions for the same reason it carries the truncation flags:
	// otherwise the identical field reads as honest in one block and silently
	// incomplete in another.
	BlockedByState   github.SeamState `json:"blockedByState"`
	SubIssueGapState github.SeamState `json:"subIssueGapState"`
	// Readiness is what the fields above amount to: ready, blocked, or provisional.
	// It is the same verdict, from the same call, that the dependencies block counted
	// this issue under — so a caller reads one answer per issue instead of deriving a
	// second from the raw fields and having it disagree. It is a readiness verdict and
	// not a ranking one: which candidate to do next stays the caller's judgment.
	//
	// The raw fields stay because the verdict is a scalar — naming an issue's actual
	// blockers still needs BlockedBy, SubIssues, and their truncation flags. BodyRefs
	// never enter it.
	Readiness    reduce.Verdict `json:"readiness"`
	AgeDays      int            `json:"ageDays"`
	InactiveDays int            `json:"inactiveDays"`
}

// gateReserve caps how many ready gates of prioritized work lead the candidate list.
// Small because an orientation read only needs the top do-first blockers, not all of
// them; capped further at half the limit (below) so the limit leaves the bugs-first
// band at least half the slots. A size trim after this reduction makes no such promise:
// it cuts from the end, so a severe one can leave only gates.
const gateReserve = 5

// ReduceRecommendations reduces the fetched open issues to ranking-input
// candidates as of now. IsBug is set by matching the issue's labels against the
// manifest's bug labels. The candidates are pre-ordered neutrally — bugs first,
// then oldest-first, then by number — so the capped list keeps the issues a caller
// is likeliest to want; this ordering is a stable pre-sort, not a recommendation,
// and the caller does the real ranking. The top ready gates of prioritized work lead
// the list (see selectWithReserve) so the most actionable next steps toward a priority
// are the last ones cut. That holds whether or not the list caps here, because a
// caller bounding the response size cuts further from the end. now is injected so the
// reduction is deterministic.
//
// caps says what the fetched repository carries, and it is applied here as well as by
// the handler: readiness rests on the per-issue seam states that application
// reconciles, so this reduction stays correct called directly — the same reason the
// dependency reduction re-applies it.
func ReduceRecommendations(issues []github.Issue, self string, totalOpen int, bugLabels []string, listLimit int, caps github.Capabilities, now time.Time) RecommendationFacts {
	issues = github.ApplyCapabilities(issues, caps)
	facts := RecommendationFacts{
		OpenIssueCount: totalOpen,
		FetchedCount:   len(issues),
		FetchTruncated: len(issues) < totalOpen,
		Limit:          listLimit,
		Candidates:     make([]RecommendationCandidate, 0, len(issues)),
	}
	bugMatcher := reduce.NewLabelMatcher(bugLabels, nil)

	// The prioritized set: fetched open issues that are milestoned or bug-labeled —
	// the downstream work a gate root blocking it is do-first toward. Built once
	// over the window, since a candidate's blocking target may itself be any fetched
	// issue, not only another candidate.
	prioritized := make(map[int]bool, len(issues))
	for _, is := range issues {
		if is.Milestone != nil || bugMatcher.MatchesAny(is.Labels) {
			prioritized[is.Number] = true
		}
	}

	candidates := make([]RecommendationCandidate, 0, len(issues))
	for _, is := range issues {
		var milestone *string
		if is.Milestone != nil {
			title := is.Milestone.Title
			milestone = &title
		}
		blocking := reduce.OpenDependencyNumbers(is.Blocking)
		// blocking is already ascending and distinct, so its prioritized subset is too.
		gatesPrioritized := make([]int, 0, len(blocking))
		for _, n := range blocking {
			if prioritized[n] {
				gatesPrioritized = append(gatesPrioritized, n)
			}
		}
		bodyRefs, bodyRefsExternal := reduce.BodyRefs(is.BodyText, self, is.Number)
		candidates = append(candidates, RecommendationCandidate{
			Number:             is.Number,
			Title:              is.Title,
			URL:                is.URL,
			IsBug:              bugMatcher.MatchesAny(is.Labels),
			Milestone:          milestone,
			BodyRefs:           bodyRefs,
			BodyRefsExternal:   bodyRefsExternal,
			BlockedBy:          reduce.OpenDependencyNumbers(is.BlockedBy),
			BlockedByExternal:  reduce.OpenExternalDependencies(is.BlockedByExternal),
			BlockedByTruncated: is.BlockedByTruncated,
			Blocking:           blocking,
			BlockingTruncated:  is.BlockingTruncated,
			GatesPrioritized:   gatesPrioritized,
			SubIssues:          reduce.OpenDependencyNumbers(is.SubIssues),
			SubIssuesTruncated: is.SubIssuesTruncated,
			SubIssuesTotal:     is.SubIssuesTotal,
			SubIssuesCompleted: is.SubIssuesCompleted,
			BlockedByState:     is.BlockedByState,
			SubIssueGapState:   is.SubIssueGapState,
			Readiness:          reduce.Readiness(is),
			AgeDays:            reduce.DaysSince(now, is.CreatedAt),
			InactiveDays:       reduce.DaysSince(now, is.LastActivityAt),
		})
	}

	// Neutral pre-sort: bugs first, then oldest-first, then number for a total
	// order. Not a ranking — just a stable order that keeps the likeliest
	// candidates when the list caps.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].IsBug != candidates[j].IsBug {
			return candidates[i].IsBug
		}
		if candidates[i].AgeDays != candidates[j].AgeDays {
			return candidates[i].AgeDays > candidates[j].AgeDays
		}
		return candidates[i].Number < candidates[j].Number
	})
	facts.ListTruncated = listLimit >= 0 && len(candidates) > listLimit
	if listLimit < 0 {
		listLimit = len(candidates)
	}
	facts.Candidates = selectWithReserve(candidates, listLimit)
	return facts
}

// isReadyGate reports whether a candidate is a ready gate of prioritized work: it
// blocks prioritized downstream work and is itself actionable now. Readiness is
// load-bearing — an itself-blocked blocker is not do-first now and would surface
// transitively through its own gate root, so it is not reserved, and an unconfirmed
// one must not take a reserved slot from a confirmed one.
//
// The readiness half is the candidate's own verdict rather than a second reading of
// the same fields, so the reserve and the dependency block cannot come to disagree
// about an issue in one response. What remains here is the half that is genuinely
// this reduction's: gating *prioritized* work, which is narrower than the dependency
// block's gate over arbitrary downstream work.
func isReadyGate(c RecommendationCandidate) bool {
	return len(c.GatesPrioritized) > 0 && c.Readiness == reduce.VerdictReady
}

// selectWithReserve picks the candidate list from the pre-sorted candidates, capped at
// the limit. It guarantees the top ready gates of prioritized work a slot so the
// do-first blocker of a priority is never evicted by the neutral pre-sort (which weighs
// neither leverage nor milestone). The reserve is bounded by gateReserve and by half
// the limit, so the limit leaves the bugs-first band at least half the slots; within
// the reserve, gates are ordered by leverage (how much prioritized work they block),
// then newest, then number, so a freshly-filed high-leverage gate wins rather than
// being evicted oldest-first. The reserve leads the list — a survival ordering, not a
// ranking, since the caller owns ranking.
func selectWithReserve(preSorted []RecommendationCandidate, limit int) []RecommendationCandidate {
	reserveCap := gateReserve
	if half := limit / 2; half < reserveCap {
		reserveCap = half
	}

	gates := make([]RecommendationCandidate, 0, reserveCap)
	if reserveCap > 0 {
		for _, c := range preSorted {
			if isReadyGate(c) {
				gates = append(gates, c)
			}
		}
		sort.SliceStable(gates, func(i, j int) bool {
			if li, lj := len(gates[i].GatesPrioritized), len(gates[j].GatesPrioritized); li != lj {
				return li > lj // more prioritized work blocked first
			}
			if gates[i].AgeDays != gates[j].AgeDays {
				return gates[i].AgeDays < gates[j].AgeDays // newest first, so a fresh gate is not evicted
			}
			return gates[i].Number > gates[j].Number // same-day tie: the newer (higher-numbered) gate wins
		})
		if len(gates) > reserveCap {
			gates = gates[:reserveCap]
		}
	}

	reserved := make(map[int]bool, len(gates))
	for _, g := range gates {
		reserved[g.Number] = true
	}
	out := make([]RecommendationCandidate, 0, min(limit, len(preSorted)))
	out = append(out, gates...)
	for _, c := range preSorted {
		if len(out) >= limit {
			break
		}
		if reserved[c.Number] {
			continue
		}
		out = append(out, c)
	}
	return out
}
