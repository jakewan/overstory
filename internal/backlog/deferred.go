package backlog

import (
	"sort"
	"time"

	"github.com/jakewan/overstory/internal/criticalpath"
	"github.com/jakewan/overstory/internal/dependency"
	"github.com/jakewan/overstory/internal/github"
	"github.com/jakewan/overstory/internal/reduce"
)

// Facts is the full backlog-review reduction: review-level identity plus
// one block per grooming signal. Repo and GeneratedAt describe the whole review,
// not any single reduction, so they live here rather than inside a block; each
// block carries its own counts and truncation seams so a caller renders them
// independently.
type Facts struct {
	Repo        string    `json:"repo"`
	GeneratedAt time.Time `json:"generatedAt"`
	// The grooming-signal blocks are pointers with omitempty so block projection can
	// omit an unrequested one from the response entirely (a nil pointer drops its
	// key, unlike a value that would serialize as an empty block). A full-composite
	// response sets every pointer, so its wire bytes are identical to the pre-
	// projection value-typed shape. A requested block whose own fetch failed is still
	// non-nil — it carries its Available:false marker — so the caller can tell "asked
	// and unavailable" from "not asked".
	Staleness    *StalenessFacts          `json:"staleness,omitempty"`
	Deferred     *DeferredFacts           `json:"deferred,omitempty"`
	AreaBalance  *AreaBalanceFacts        `json:"areaBalance,omitempty"`
	Quality      *QualityFacts            `json:"quality,omitempty"`
	Overlap      *OverlapFacts            `json:"overlap,omitempty"`
	CrossRef     *CrossRefFacts           `json:"crossRef,omitempty"`
	Dependencies *dependency.Facts        `json:"dependencies,omitempty"`
	Trajectory   *TrajectoryFacts         `json:"trajectory,omitempty"`
	PRTrajectory *PRTrajectoryFacts       `json:"prTrajectory,omitempty"`
	CriticalPath *criticalpath.Facts      `json:"criticalPath,omitempty"`
	OpenIssueSet reduce.OpenIssueSetFacts `json:"openIssueSet"`
	RateLimit    *reduce.RateLimitFacts   `json:"rateLimit,omitempty"`
	// SizeBound is set only when the response had to be trimmed to fit the
	// configured byte budget; absent (nil) on a response that fit untouched.
	SizeBound *reduce.SizeBoundFacts `json:"sizeBound,omitempty"`
}

// DeferredFacts is the compact result of the deferred-issue reduction: open
// issues bearing a maintainer-declared "deferred" label, surfaced for re-
// evaluation. Configured is true exactly when the repo declared deferred labels
// (len(labels) > 0); when false the reduction is a no-op — empty list, zero
// count — rather than an error, because "deferred" is repo-specific and has no
// generic default to guess from. OpenIssueCount stays exact even when the fetch
// window is truncated, which FetchTruncated marks.
type DeferredFacts struct {
	Configured       bool            `json:"configured"`
	ConfiguredLabels []string        `json:"configuredLabels"`
	DeferredCount    int             `json:"deferredCount"`
	FetchedCount     int             `json:"fetchedCount"`
	OpenIssueCount   int             `json:"openIssueCount"`
	DeferredIssues   []DeferredIssue `json:"deferredIssues"`
	Limit            int             `json:"limit"`
	ListTruncated    bool            `json:"listTruncated"`
	FetchTruncated   bool            `json:"fetchTruncated"`
}

// DeferredIssue is one parked open issue reduced to its identifying facts plus
// the deferred labels it matched. InactiveDays is measured from the last human
// activity; AgeDays from creation.
//
// LabelsTruncated carries the issue's whole-label-set truncation (more labels than
// the per-issue fetch cap read), not a signal scoped to MatchedLabels: a
// matchedLabelsTruncated name would over-promise, implying a deferred label is
// definitely missing when the truncated tail may hold only non-deferred labels. It
// means only that MatchedLabels *may* be incomplete — a conservative over-report
// (never claims a capped list is whole), so a renderer should read it as "possibly
// missing a tail label", not a precise matched-list signal.
//
// BodyRefs are the distinct references to this repository's issues parsed from the
// issue body, ascending, with pull-request references and the issue's own number
// excluded — what the parked issue's body cites, not which way the relationship
// runs: a body names the issues it blocks or split out of it as readily as those
// that block it, so a ref is never a gate. A reference qualified with this
// repository's own name counts. It is parsed from GitHub's plaintext body
// (bodyText), which keeps code spans and fenced blocks, so a reference quoted as
// code is parsed too. bodyText
// keeps only a link's text, not its target, so a markdown link is read by what it
// says: `[#5](…/other/repo/issues/5)` reads as local 5, and a link whose text holds
// no reference is not seen at all. Non-nil even when empty, so it serializes as []
// rather than null. It is a heuristic proxy for stated cross-references,
// complementary to the authoritative BlockedBy below.
//
// BodyRefsExternal are the body's references outside this repository — another
// repository's issue or a fork's (see reduce.ForeignRef) — distinct and ordered by
// qualifier then number. They are a separate field because a foreign number read as
// local names a different issue. They are what the text says rather than
// dependency edges: an entry can be closed, a pull request, or not exist, so it
// never gates. Non-nil even when empty.
//
// BlockedBy are the ascending, distinct numbers of the issue's still-open native
// GitHub blocked-by edges — the dependency signal recorded on the issue for what
// gates it: a closed blocker is omitted (it no longer gates), and a PR can never appear
// (the edge is issue-to-issue). Unlike BodyRefs, the open/closed determination needs
// no open-issue-set resolution — the edge carries the state. Non-nil even when empty.
// BlockedByExternal is the same signal for blockers in other repositories, each
// carrying the repository that qualifies its number, since a bare foreign number
// would read as a local issue. It gates identically — an open blocker gates wherever
// it lives — and is a separate field only because the numbers are not interchangeable.
// BlockedByTruncated is true when the issue has more native edges than the fetch
// window read, so absence past the window is not proof the issue is unblocked; it
// bounds both lists, which come from one connection.
//
// Blocking is the reverse direction: the ascending, distinct numbers of the
// still-open downstream issues this one gates — what closing it would help unblock.
// Reduced like BlockedBy, mirrored, except that a cross-repository edge is dropped
// rather than carried separately: it tells a maintainer
// how much downstream work a parked issue stands in front of, not just whether the
// parked issue is itself blocked. It is a gate this issue contributes, not
// necessarily the only one, so a downstream issue stays blocked at least until every
// issue blocking it closes, and longer while it has a sub-issue gap. Non-nil even when empty; BlockingTruncated marks more native
// blocking edges than the fetch window read.
//
// SubIssues are the ascending, distinct numbers of the parked issue's still-open
// same-repository child issues — the hierarchy form of the same gate: a parent with
// open children is not startable, however quiet it looks. Reduced like BlockedBy
// except for the cross-repository case (closed children omitted, a PR can never appear, cross-repository
// children dropped). Non-nil even when empty; SubIssuesTruncated marks more native
// children than the fetch window read.
//
// SubIssuesTotal and SubIssuesCompleted are GitHub's authoritative subIssuesSummary
// counts over *all* children — every repository, never capped — so SubIssuesTotal
// minus SubIssuesCompleted is an upper bound on the open children and may exceed
// len(SubIssues) when children are cross-repository or beyond the window. That gap is
// the only signal exposing a parent gated entirely by hidden children: an empty
// SubIssues with a positive gap is a hidden gate, not readiness. It is a bound, not
// an equality (a not-planned closure can leave the gap one high), but it errs only
// toward over-reporting the gate, so it never reads a gated parent as ready.
type DeferredIssue struct {
	Number             int                  `json:"number"`
	Title              string               `json:"title"`
	URL                string               `json:"url"`
	MatchedLabels      []string             `json:"matchedLabels"`
	LabelsTruncated    bool                 `json:"labelsTruncated"`
	BodyRefs           []int                `json:"bodyRefs"`
	BodyRefsExternal   []reduce.ForeignRef  `json:"bodyRefsExternal"`
	BlockedBy          []int                `json:"blockedBy"`
	BlockedByExternal  []reduce.ExternalRef `json:"blockedByExternal"`
	BlockedByTruncated bool                 `json:"blockedByTruncated"`
	Blocking           []int                `json:"blocking"`
	BlockingTruncated  bool                 `json:"blockingTruncated"`
	SubIssues          []int                `json:"subIssues"`
	SubIssuesTruncated bool                 `json:"subIssuesTruncated"`
	SubIssuesTotal     int                  `json:"subIssuesTotal"`
	SubIssuesCompleted int                  `json:"subIssuesCompleted"`
	// BlockedByState and SubIssueGapState carry the seam availability of the edge
	// fields above, for the same reason the truncation flags travel with them: this
	// block projects the same source fields as the dependencies block, so the identical
	// field must not read as honest in one and silently incomplete in the other.
	BlockedByState   github.SeamState `json:"blockedByState"`
	SubIssueGapState github.SeamState `json:"subIssueGapState"`
	// Readiness is what the edge fields above amount to: ready, blocked, or
	// provisional. It travels with those fields for the same reason their seam and
	// truncation companions do — it is the verdict the dependencies block counted this
	// issue under, from the same call, so a deferred issue cannot read as ready here
	// while that block reports it provisional.
	Readiness           reduce.Verdict `json:"readiness"`
	InactiveDays        int            `json:"inactiveDays"`
	AgeDays             int            `json:"ageDays"`
	LastHumanActivityAt time.Time      `json:"lastHumanActivityAt"`
}

// DeferredOrder is the order deferred issues are listed in. It decides more than
// presentation: a list limit or a response size bound cuts from the end, so the order
// chooses which parked issues survive the cut.
type DeferredOrder string

const (
	// DeferredMostInactive lists the longest-inactive issues first, for grooming.
	DeferredMostInactive DeferredOrder = "mostInactive"
	// DeferredRecentlyActive lists the most recently active issues first, for a caller
	// picking recent work back up.
	DeferredRecentlyActive DeferredOrder = "recentlyActive"
)

// ReduceDeferred reduces the fetched open issues to deferred facts as of now: the
// issues carrying at least one configured deferred label, matched case-
// insensitively. totalOpen is the repository's exact open count, so
// OpenIssueCount stays accurate even when fewer issues were fetched; the listed
// issues are sorted by order and then capped at listLimit, so the cap keeps the end
// the caller asked for. Any order other than DeferredRecentlyActive sorts most-inactive
// first. With no configured labels the result is a no-op — Configured false,
// empty list — since "deferred" has no generic default. now is injected so the
// reduction is deterministic.
//
// Ordering caveat: InactiveDays derives from an issue's last human activity,
// which falls back to creation time when the issue has no human comments. Parked
// issues usually have none, so for them "most-inactive first" degrades to
// "oldest-created first" — an age proxy, not time-since-parked. The truer signal
// (when the deferred label was applied) needs the issue timeline, which this
// reduction deliberately does not fetch.
//
// caps says what the fetched repository carries, and it is applied here as well as by
// the handler: readiness rests on the per-issue seam states that application
// reconciles, so this reduction stays correct called directly — the same reason the
// dependency reduction re-applies it.
func ReduceDeferred(issues []github.Issue, self string, totalOpen int, labels []string, order DeferredOrder, listLimit int, caps github.Capabilities, now time.Time) DeferredFacts {
	issues = github.ApplyCapabilities(issues, caps)
	facts := DeferredFacts{
		Configured:       len(labels) > 0,
		ConfiguredLabels: append(make([]string, 0, len(labels)), labels...),
		FetchedCount:     len(issues),
		OpenIssueCount:   totalOpen,
		Limit:            listLimit,
		FetchTruncated:   len(issues) < totalOpen,
		DeferredIssues:   make([]DeferredIssue, 0),
	}
	if !facts.Configured {
		return facts
	}

	matches := deferredMatches(issues, labels)

	deferred := make([]DeferredIssue, 0, len(matches))
	for _, is := range issues {
		matched, ok := matches[is.Number]
		if !ok {
			continue
		}
		bodyRefs, bodyRefsExternal := reduce.BodyRefs(is.BodyText, self, is.Number)
		deferred = append(deferred, DeferredIssue{
			Number:              is.Number,
			Title:               is.Title,
			URL:                 is.URL,
			MatchedLabels:       matched,
			LabelsTruncated:     is.LabelsTruncated,
			BodyRefs:            bodyRefs,
			BodyRefsExternal:    bodyRefsExternal,
			BlockedBy:           reduce.OpenDependencyNumbers(is.BlockedBy),
			BlockedByExternal:   reduce.OpenExternalDependencies(is.BlockedByExternal),
			BlockedByTruncated:  is.BlockedByTruncated,
			Blocking:            reduce.OpenDependencyNumbers(is.Blocking),
			BlockingTruncated:   is.BlockingTruncated,
			SubIssues:           reduce.OpenDependencyNumbers(is.SubIssues),
			SubIssuesTruncated:  is.SubIssuesTruncated,
			SubIssuesTotal:      is.SubIssuesTotal,
			SubIssuesCompleted:  is.SubIssuesCompleted,
			BlockedByState:      is.BlockedByState,
			SubIssueGapState:    is.SubIssueGapState,
			Readiness:           reduce.Readiness(is),
			InactiveDays:        reduce.DaysSince(now, is.LastActivityAt),
			AgeDays:             reduce.DaysSince(now, is.CreatedAt),
			LastHumanActivityAt: is.LastActivityAt,
		})
	}

	facts.DeferredCount = len(deferred) // count is not capped; only the list is

	// Ties are broken by issue number for deterministic output. Recent activity
	// compares instants rather than whole days, so a cut inside one day still drops
	// the older issue.
	sort.Slice(deferred, func(i, j int) bool {
		if order == DeferredRecentlyActive {
			if a, b := deferred[i].LastHumanActivityAt, deferred[j].LastHumanActivityAt; !a.Equal(b) {
				return a.After(b)
			}
			return deferred[i].Number < deferred[j].Number
		}
		if deferred[i].InactiveDays != deferred[j].InactiveDays {
			return deferred[i].InactiveDays > deferred[j].InactiveDays
		}
		return deferred[i].Number < deferred[j].Number
	})

	if listLimit >= 0 && len(deferred) > listLimit {
		facts.ListTruncated = true
		deferred = deferred[:listLimit]
	}
	facts.DeferredIssues = deferred
	return facts
}

// deferredMatches is the single deferred-classification source for the backlog
// staleness/deferred pair: it maps each fetched issue carrying at least one
// configured deferred label to those matched labels (sorted). Deferred matching
// is the explicit-list case of the shared matcher (no prefix rules) — "deferred"
// is a curated subset of status labels, where a prefix would over-match. With no
// configured labels it returns an empty map, so callers treat "unconfigured" as
// "nothing deferred" uniformly. It ranges the full window, never a capped list.
func deferredMatches(issues []github.Issue, labels []string) map[int][]string {
	if len(labels) == 0 {
		return map[int][]string{}
	}
	matcher := reduce.NewLabelMatcher(labels, nil)
	out := make(map[int][]string, len(issues))
	for _, is := range issues {
		matched := make([]string, 0, len(is.Labels))
		for _, name := range is.Labels {
			if m, ok := matcher.Match(name); ok {
				matched = append(matched, m)
			}
		}
		if len(matched) == 0 {
			continue
		}
		sort.Strings(matched) // deterministic order regardless of GitHub's label ordering
		out[is.Number] = matched
	}
	return out
}

// DeferredNumbers returns the set of fetched issue numbers carrying at least one
// configured deferred label — the staleness reduction's exclusion set. It draws
// on the same classification ReduceDeferred uses, over the full fetched window
// (not the capped list), so staleness and deferred never disagree about which
// issues are parked.
func DeferredNumbers(issues []github.Issue, labels []string) map[int]bool {
	matches := deferredMatches(issues, labels)
	nums := make(map[int]bool, len(matches))
	for n := range matches {
		nums[n] = true
	}
	return nums
}
