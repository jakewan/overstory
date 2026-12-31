package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jakewan/overstory/internal/github"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var updateWire = flag.Bool("update", false, "rewrite the saved wire replies under testdata/wire")

const (
	// wireTimeout bounds each wait for a reply, and for the server to stop, so one
	// that never comes fails its own case instead of hanging the run.
	wireTimeout = 10 * time.Second

	wireInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	wireInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

	// wireLatestMeta is what each request carries from protocol version 2026-07-28
	// on, which has no handshake. The server answers such a request in a different
	// shape, so a reply saved from an older session does not stand for it.
	wireLatestMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}`
)

// wireSession is a client that speaks raw JSON lines to a running server. The
// SDK's own client decodes each reply into Go values, dropping any field it does
// not know, and a test written on it sees only what it asserts.
type wireSession struct {
	t       *testing.T
	in      *io.PipeWriter
	replies chan []byte
	// done closes once the server's run has ended and runErr says how. The output
	// closes earlier, so replies ending does not make runErr safe to read.
	done   chan struct{}
	runErr error
	// stdout stands in for the process's own while the server runs.
	stdout *os.File
}

// startWire serves srv over pipes. mcp.IOTransport and the production
// mcp.StdioTransport share one connection implementation in the SDK, so the
// bytes read here are the bytes a stdio client receives. If that ever stops
// being true, these tests cover only the pipe transport.
func startWire(t *testing.T, srv *mcp.Server) *wireSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &wireSession{t: t, in: inW, replies: make(chan []byte), done: make(chan struct{})}

	// In production stdout is the protocol stream, so a print from a handler
	// corrupts it. Here the stream is a pipe, and the print would go unseen.
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("create stand-in stdout: %v", err)
	}
	s.stdout = stdout
	original := os.Stdout
	os.Stdout = stdout
	t.Cleanup(func() {
		// A case that failed partway has left the server running. Stop it before
		// giving stdout back, so a late print cannot race the swap.
		if err := errors.Join(inW.Close(), outR.Close()); err != nil {
			t.Errorf("close session pipes: %v", err)
		}
		select {
		case <-s.done:
		case <-time.After(wireTimeout):
			t.Errorf("server still running %s after its test ended", wireTimeout)
		}
		os.Stdout = original
		if err := stdout.Close(); err != nil {
			t.Errorf("close stand-in stdout: %v", err)
		}
	})

	go func() {
		defer close(s.done)
		s.runErr = srv.Run(t.Context(), &mcp.IOTransport{Reader: inR, Writer: outW})
		if err := outW.Close(); err != nil {
			t.Errorf("close server output: %v", err)
		}
	}()
	go func() {
		defer close(s.replies)
		r := bufio.NewReader(outR)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				s.replies <- line
			}
			if err != nil {
				return
			}
		}
	}()
	return s
}

// send writes one message as a line of input.
func (s *wireSession) send(message string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, message+"\n"); err != nil {
		s.t.Fatalf("send %s: %v", message, err)
	}
}

// ask sends a request and returns the next line the server writes. Reading each
// reply before sending more input keeps the exchange clear of the shutdown race
// that drops replies once input closes.
func (s *wireSession) ask(request string) []byte {
	s.t.Helper()
	s.send(request)
	select {
	case line, ok := <-s.replies:
		if !ok {
			s.t.Fatalf("server ended the session without answering %s: %v", request, s.wait())
		}
		return line
	case <-time.After(wireTimeout):
		s.t.Fatalf("no reply within %s to %s", wireTimeout, request)
	}
	return nil
}

// handshake completes the initialize exchange that sessions before protocol
// version 2026-07-28 open with.
func (s *wireSession) handshake() {
	s.t.Helper()
	s.ask(wireInitialize)
	s.send(wireInitialized)
}

// wait returns how the server's run ended, once it has.
func (s *wireSession) wait() error {
	s.t.Helper()
	select {
	case <-s.done:
		return s.runErr
	case <-time.After(wireTimeout):
		s.t.Fatalf("server still running %s after its session ended", wireTimeout)
	}
	return nil
}

// finish disconnects and fails on anything the server wrote beyond the replies
// already read, to its session or to stdout, since a client would have received
// that too. It leaves how the run ended to cmd/overstory, which decides which
// endings are failures.
func (s *wireSession) finish() {
	s.t.Helper()
	if err := s.in.Close(); err != nil {
		s.t.Errorf("close server input: %v", err)
	}
	timeout := time.After(wireTimeout)
	for {
		select {
		case line, ok := <-s.replies:
			if !ok {
				if err := s.wait(); err != nil {
					s.t.Logf("server run ended: %v", err)
				}
				s.assertStdoutUnused()
				return
			}
			s.t.Errorf("server sent an unexpected extra message: %s", line)
		case <-timeout:
			s.t.Fatalf("server still running %s after its input closed", wireTimeout)
		}
	}
}

// assertStdoutUnused fails if anything was printed while the server ran.
func (s *wireSession) assertStdoutUnused() {
	s.t.Helper()
	printed, err := os.ReadFile(s.stdout.Name())
	if err != nil {
		s.t.Fatalf("read stand-in stdout: %v", err)
	}
	if len(printed) != 0 {
		s.t.Errorf("server printed to stdout, which corrupts the protocol stream: %s", printed)
	}
}

// wireExchange runs one session against srv and returns its reply to request,
// which is the session's first message unless handshake is set.
func wireExchange(t *testing.T, srv *mcp.Server, handshake bool, request string) []byte {
	t.Helper()
	s := startWire(t, srv)
	if handshake {
		s.handshake()
	}
	reply := s.ask(request)
	s.finish()
	return reply
}

// wireCall renders a tools/call request around arguments given as raw JSON, so a
// case controls their exact spelling.
func wireCall(tool, arguments string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, arguments)
}

// wireServer builds a server that reaches neither GitHub nor the developer's own
// manifests, and whose output does not depend on when it runs.
func wireServer(t *testing.T, fetcher github.Fetcher, manifest string) *mcp.Server {
	t.Helper()
	return New(
		WithFetcher(fetcher),
		WithManifestRoot(writeManifestDir(t, manifest)),
		WithClock(func() time.Time { return fixedClock }),
	)
}

const (
	wireBareManifest = "acme/widgets: {}\n"
	wireRepoArgs     = `{"owner":"acme","repo":"widgets"}`
	wireListRequest  = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	wireWindowArgs   = `"author":"alice","since":"2026-05-01T00:00:00Z","until":"2026-06-01T00:00:00Z"`
)

// TestWireReplies pins the JSON a client receives, each reply whole, for the
// start of a session, the tool list, each tool, and the requests a client gets
// wrong. A dependency upgrade can change these replies with every other test
// still passing, so a difference here is a change to the published output: review
// it as one, then rewrite the saved replies with the command the failure prints.
func TestWireReplies(t *testing.T) {
	at := time.Date(2026, 5, 15, 12, 0, 0, 0, time.UTC)
	reset := fixedClock.Add(time.Hour)
	counts := withBudget(sixCounts(12, 3, 5, 7, 9, 4), 4500, reset)
	events := eventsWithBudget([]github.IssueEvent{
		mEvent(1, "labeled", "alice", at, 100, false),
		mEvent(2, "closed", "alice", at.Add(time.Hour), 100, false),
	}, 4900, reset)
	tracks := github.MilestoneListResult{
		Milestones: []github.Milestone{{
			Number: 7, Title: `M12 <beta> & "é"`, URL: "u7", OpenIssues: 5, ClosedIssues: 1,
			Description: "**Foundation** (critical-path): #10 #11\n\n**Picker UX**:\n\n- [x] #20\n- [ ] #21\n- [x] ~~#22~~\n",
		}},
		TotalOpen: 1,
	}

	tests := []struct {
		// name is also the saved reply's file name.
		name     string
		fetcher  fakeFetcher
		manifest string
		request  string
		// noHandshake sends the request as the session's first message.
		noHandshake bool
		// tool names the tool a successful call exercises. Its result carries the
		// facts twice, which must agree.
		tool string
		// elideTools saves the reply without its tool list, after checking that the
		// list is the one tools-list already saves.
		elideTools bool
	}{
		{name: "initialize", noHandshake: true, request: wireInitialize},
		{
			name: "initialize-unknown-version", noHandshake: true,
			request: strings.Replace(wireInitialize, "2025-06-18", "2099-01-01", 1),
		},
		{
			name: "discover", noHandshake: true,
			request: `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + wireLatestMeta + `}}`,
		},
		{name: "before-initialize", noHandshake: true, request: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`},
		{name: "tools-list", request: wireListRequest},

		{
			name: "latest-tools-list", noHandshake: true, elideTools: true,
			request: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + wireLatestMeta + `}}`,
		},
		{
			name: "latest-tool-call", noHandshake: true, tool: "authored_activity", fetcher: authoredFetcher(counts, nil),
			request: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"authored_activity","arguments":{"owner":"acme","repo":"widgets",` + wireWindowArgs + `},` + wireLatestMeta + `}}`,
		},
		{
			name: "latest-error-absent-arguments", noHandshake: true,
			request: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"project_summary",` + wireLatestMeta + `}}`,
		},
		{
			name: "latest-error-unknown-version", noHandshake: true,
			request: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + strings.Replace(wireLatestMeta, "2026-07-28", "2099-01-01", 1) + `}}`,
		},

		{name: "backlog-review", tool: "backlog_review", fetcher: backlogProjectionFetcher(), manifest: backlogProjectionManifest, request: wireCall("backlog_review", wireRepoArgs)},
		{name: "project-summary", tool: "project_summary", fetcher: summaryProjectionFetcher(), manifest: summaryProjectionManifest, request: wireCall("project_summary", wireRepoArgs)},
		{name: "milestone-tracks", tool: "milestone_tracks", fetcher: fakeFetcher{milestones: tracks}, request: wireCall("milestone_tracks", wireRepoArgs)},
		{name: "authored-activity", tool: "authored_activity", fetcher: authoredFetcher(counts, nil), request: wireCall("authored_activity", `{"owner":"acme","repo":"widgets",`+wireWindowArgs+`}`)},
		{
			name: "authored-activity-batch", tool: "authored_activity_batch",
			fetcher: authoredBatchFetcher(map[string]authoredCanned{"acme/widgets": {result: counts}, "ghost/missing": {err: github.ErrRepoNotFound}}),
			request: wireCall("authored_activity_batch", `{"repos":["acme/widgets","ghost/missing"],`+wireWindowArgs+`}`),
		},
		{name: "maintenance-activity", tool: "maintenance_activity", fetcher: fakeFetcher{eventsResult: events}, request: wireCall("maintenance_activity", `{"owner":"acme","repo":"widgets",`+wireWindowArgs+`}`)},
		{
			name: "maintenance-activity-batch", tool: "maintenance_activity_batch",
			fetcher: fakeFetcher{eventsByRepo: map[string]eventsCanned{"acme/widgets": {result: events}, "ghost/missing": {err: github.ErrRepoNotFound}}},
			request: wireCall("maintenance_activity_batch", `{"repos":["acme/widgets","ghost/missing"],`+wireWindowArgs+`}`),
		},

		{name: "error-null-arguments", request: wireCall("project_summary", `null`)},
		{name: "error-absent-arguments", request: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"project_summary"}}`},
		{name: "error-wrong-type", request: wireCall("backlog_review", `{"owner":"acme","repo":"widgets","limit":"ten"}`)},
		{name: "error-limit-out-of-range", request: wireCall("backlog_review", `{"owner":"acme","repo":"widgets","limit":0}`)},
		{name: "error-value-not-allowed", request: wireCall("backlog_review", `{"owner":"acme","repo":"widgets","deferredOrder":"newest"}`)},
		{name: "error-unknown-tool", request: wireCall("no_such_tool", `{}`)},
		{name: "error-unknown-method", request: `{"jsonrpc":"2.0","id":2,"method":"no/such/method","params":{}}`},
		{name: "error-repo-not-found", fetcher: fakeFetcher{err: github.ErrRepoNotFound}, request: wireCall("project_summary", wireRepoArgs)},
	}

	saved := make(map[string]bool, len(tests))
	called := make(map[string]bool, len(tests))
	for _, tt := range tests {
		saved[tt.name+".json"] = true
		called[tt.tool] = true
		t.Run(tt.name, func(t *testing.T) {
			manifest := tt.manifest
			if manifest == "" {
				manifest = wireBareManifest
			}
			reply := wireExchange(t, wireServer(t, tt.fetcher, manifest), !tt.noHandshake, tt.request)

			if tt.tool != "" {
				assertFactsAgree(t, reply)
				assertNoNulls(t, reply)
			}
			if tt.elideTools {
				list := wireExchange(t, wireServer(t, fakeFetcher{}, wireBareManifest), true, wireListRequest)
				reply = elideTools(t, reply, listedTools(t, list))
			}
			assertSavedReply(t, tt.name, reply)
		})
	}

	// A renamed or deleted case would otherwise leave a file that nothing checks.
	files, err := os.ReadDir(wireDir)
	if err != nil {
		t.Fatalf("list saved replies: %v", err)
	}
	for _, f := range files {
		if !saved[f.Name()] {
			t.Errorf("%s matches no case; delete it", fromRepoRoot(filepath.Join(wireDir, f.Name())))
		}
	}

	for _, tool := range toolNames(t) {
		if !called[tool] {
			t.Errorf("no case saves a successful %s call; add one", tool)
		}
	}
}

// toolNames returns the name of every tool the server lists.
func toolNames(t *testing.T) []string {
	t.Helper()
	var tools []struct {
		Name string `json:"name"`
	}
	list := wireExchange(t, wireServer(t, fakeFetcher{}, wireBareManifest), true, wireListRequest)
	if err := json.Unmarshal(listedTools(t, list), &tools); err != nil {
		t.Fatalf("decode tool list: %v", err)
	}
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	return names
}

// listedTools returns the tool list exactly as a tools/list reply spells it.
func listedTools(t *testing.T, reply []byte) []byte {
	t.Helper()
	var message struct {
		Result struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply, &message); err != nil {
		t.Fatalf("decode tools/list reply: %v", err)
	}
	if len(message.Result.Tools) == 0 {
		t.Fatalf("reply lists no tools: %s", reply)
	}
	return message.Result.Tools
}

// elideTools empties the tool list in reply, failing unless it is tools.
func elideTools(t *testing.T, reply, tools []byte) []byte {
	t.Helper()
	if got := listedTools(t, reply); !bytes.Equal(got, tools) {
		t.Fatalf("tool list differs from the one tools-list saves: %s", firstDifference(string(tools), string(got)))
	}
	return bytes.Replace(reply, tools, []byte("[]"), 1)
}

// TestWireEmptyListsAreNotNull pins that no tool sends null where it has nothing
// to report. The saved replies cannot show this for a list their case happens to
// fill, and a list inside another list's entries exists only when there is an
// entry to hold it, so each tool runs against both kinds of emptiness.
func TestWireEmptyListsAreNotNull(t *testing.T) {
	windowArgs := `{"owner":"acme","repo":"widgets",` + wireWindowArgs + `}`
	batchArgs := `{"repos":["acme/widgets"],` + wireWindowArgs + `}`
	arguments := map[string]string{
		"backlog_review":             wireRepoArgs,
		"project_summary":            wireRepoArgs,
		"milestone_tracks":           wireRepoArgs,
		"authored_activity":          windowArgs,
		"authored_activity_batch":    batchArgs,
		"maintenance_activity":       windowArgs,
		"maintenance_activity_batch": batchArgs,
	}
	repositories := []struct {
		name     string
		fetcher  fakeFetcher
		manifest string
	}{
		{name: "empty repository", manifest: wireBareManifest},
		{
			// The milestones hold no issue, one of them has no tracks and the other's
			// track names only another repository's issue, the critical-path stream has
			// no members, and the issue has no edges or references.
			name:     "entries with nothing in them",
			manifest: backlogProjectionManifest,
			fetcher: fakeFetcher{
				result: github.IssueListResult{Issues: []github.Issue{deferredIssue(1, daysAgo(100), "deferred")}, TotalOpen: 1},
				milestones: github.MilestoneListResult{
					Milestones: []github.Milestone{
						{Number: 7, Title: "M7", URL: "u7"},
						{Number: 8, Title: "M8", URL: "u8", Description: "**Elsewhere**: other/repo#5\n"},
					},
					TotalOpen: 2,
				},
			},
		},
	}
	tools := toolNames(t)
	for _, repository := range repositories {
		for _, tool := range tools {
			t.Run(repository.name+"/"+tool, func(t *testing.T) {
				args, ok := arguments[tool]
				if !ok {
					t.Fatalf("no arguments for %s; add them", tool)
				}
				reply := wireExchange(t, wireServer(t, repository.fetcher, repository.manifest), true, wireCall(tool, args))
				assertFactsAgree(t, reply)
				assertNoNulls(t, reply)
			})
		}
	}
}

// TestWireIntegralLimitSpelling pins that a whole number written with a decimal
// point means the same as without one, since JSON does not distinguish them.
func TestWireIntegralLimitSpelling(t *testing.T) {
	reply := func(limit string) string {
		srv := wireServer(t, backlogProjectionFetcher(), backlogProjectionManifest)
		got := wireExchange(t, srv, true, wireCall("backlog_review", `{"owner":"acme","repo":"widgets","limit":`+limit+`}`))
		assertFactsAgree(t, got)
		return string(got)
	}
	if plain, decimal := reply("2"), reply("2.0"); plain != decimal {
		t.Errorf("limit 2.0 and limit 2 differ: %s", firstDifference(plain, decimal))
	}
}

// assertNoNulls fails on each null in a tool result. A nil Go slice encodes as
// null, which a client that loops over the list may not expect.
func assertNoNulls(t *testing.T, reply []byte) {
	t.Helper()
	var message struct {
		Result struct {
			StructuredContent any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply, &message); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch v := value.(type) {
		case nil:
			t.Errorf("%s is null", path)
		case map[string]any:
			for key, child := range v {
				walk(path+"."+key, child)
			}
		case []any:
			for i, child := range v {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		}
	}
	walk("structuredContent", message.Result.StructuredContent)
}

// assertFactsAgree fails unless the reply is a successful tool result whose text
// block and structured content hold the same facts. A client may read either, so
// a disagreement can give two clients different answers.
func assertFactsAgree(t *testing.T, reply []byte) {
	t.Helper()
	var message struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply, &message); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	res := message.Result
	if res.IsError || len(res.Content) != 1 || res.StructuredContent == nil {
		t.Fatalf("reply is not a successful result with one text block and structured content: %s", reply)
	}
	var text any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &text); err != nil {
		t.Fatalf("decode text block: %v", err)
	}
	if !reflect.DeepEqual(text, res.StructuredContent) {
		t.Error("the text block and the structured content hold different facts")
	}
}

var wireDir = filepath.Join("testdata", "wire")

// fromRepoRoot spells a path in this package the way a reader at the repository
// root needs it, as the rewrite command does.
func fromRepoRoot(path string) string { return filepath.Join("internal", "server", path) }

// assertSavedReply compares a reply with its saved copy, or rewrites the copy
// under -update. The copy is indented so a change reads as a line diff;
// json.Indent alters only whitespace, so key order, number spelling and escaping
// are compared as sent.
func assertSavedReply(t *testing.T, name string, reply []byte) {
	t.Helper()
	var got bytes.Buffer
	if err := json.Indent(&got, bytes.TrimSpace(reply), "", "  "); err != nil {
		t.Fatalf("reply is not valid JSON: %v\n%s", err, reply)
	}
	got.WriteByte('\n')

	path := filepath.Join(wireDir, name+".json")
	if *updateWire {
		if err := os.MkdirAll(wireDir, 0o755); err != nil {
			t.Fatalf("create %s: %v", wireDir, err)
		}
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatalf("save reply: %v", err)
		}
		return
	}

	const rewrite = "go test ./internal/server -run TestWire -update"
	want, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no saved reply at %s; create it with: %s", fromRepoRoot(path), rewrite)
	}
	if err != nil {
		t.Fatalf("read saved reply: %v", err)
	}
	if got.String() != string(want) {
		t.Errorf("what a client receives has changed from %s\n%s\nIf the change is intended, run this and review the diff: %s",
			fromRepoRoot(path), firstDifference(string(want), got.String()), rewrite)
	}
}

// firstDifference describes where two texts first part, showing only the text
// around that point because a line holding a whole text block runs to kilobytes.
func firstDifference(want, got string) string {
	const before, after = 60, 100
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	around := func(s string) string {
		return s[max(0, min(i, len(s))-before):min(len(s), i+after)]
	}
	return fmt.Sprintf("first difference on line %d:\n  want …%q…\n  got  …%q…", 1+strings.Count(want[:i], "\n"), around(want), around(got))
}
