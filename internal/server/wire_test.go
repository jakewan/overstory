package server

import (
	"bufio"
	"bytes"
	"context"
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
	// wireTimeout bounds every wait on the server, so a reply that never comes
	// fails its own case instead of hanging the run.
	wireTimeout = 10 * time.Second

	wireInitialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	wireInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

// wireSession is a client that speaks raw JSON lines to a running server. The
// SDK's own client decodes each reply into Go values, which hides what was
// actually sent: a field it does not know, a changed error code, a number's
// spelling.
type wireSession struct {
	t       *testing.T
	in      *io.PipeWriter
	replies chan []byte
	// runErr is how the server's run ended. It is set before replies closes, so
	// read it only once replies has.
	runErr error
}

// startWire serves srv over pipes. mcp.IOTransport and the production
// mcp.StdioTransport share one connection implementation in the SDK, so the
// bytes read here are the bytes a stdio client receives. If that ever stops
// being true, these tests cover only the pipe transport.
func startWire(t *testing.T, srv *mcp.Server) *wireSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &wireSession{t: t, in: inW, replies: make(chan []byte)}

	go func() {
		s.runErr = srv.Run(context.Background(), &mcp.IOTransport{Reader: inR, Writer: outW})
		if err := outW.Close(); err != nil {
			t.Errorf("close server output: %v", err)
		}
	}()
	go func() {
		defer close(s.replies)
		r := bufio.NewReader(outR)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			s.replies <- line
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
			s.t.Fatalf("server ended the session without answering %s: %v", request, s.runErr)
		}
		return line
	case <-time.After(wireTimeout):
		s.t.Fatalf("no reply within %s to %s", wireTimeout, request)
	}
	return nil
}

// handshake completes the initialize exchange every tool call depends on.
func (s *wireSession) handshake() {
	s.t.Helper()
	s.ask(wireInitialize)
	s.send(wireInitialized)
}

// finish disconnects and fails on anything the server wrote beyond the replies
// already read, since a client would have received that too.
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
				return
			}
			s.t.Errorf("server sent an unexpected extra message: %s", line)
		case <-timeout:
			s.t.Fatalf("server still running %s after its input closed", wireTimeout)
		}
	}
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
	wireWindowArgs   = `"author":"alice","since":"2026-05-01T00:00:00Z","until":"2026-06-01T00:00:00Z"`
)

// TestWireReplies pins the exact JSON a client receives, whole, for the session
// handshake, the tool list, each tool, and the requests a client gets wrong. A
// dependency upgrade can change any of it with every other test still passing,
// so a difference here is a change to the published output: review it as one,
// then rewrite the saved replies with the command the failure prints.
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
			Number: 7, Title: "M12", URL: "u7", OpenIssues: 5, ClosedIssues: 1,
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
		// facts marks a successful tool call, whose result carries its facts twice.
		facts bool
	}{
		{name: "initialize", noHandshake: true, request: wireInitialize},
		{
			name: "initialize-unknown-version", noHandshake: true,
			request: strings.Replace(wireInitialize, "2025-06-18", "2099-01-01", 1),
		},
		{
			name: "discover", noHandshake: true,
			request: `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}`,
		},
		{name: "before-initialize", noHandshake: true, request: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`},
		{name: "tools-list", request: `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`},

		{name: "backlog-review", facts: true, fetcher: backlogProjectionFetcher(), manifest: backlogProjectionManifest, request: wireCall("backlog_review", wireRepoArgs)},
		{name: "project-summary", facts: true, fetcher: summaryProjectionFetcher(), manifest: summaryProjectionManifest, request: wireCall("project_summary", wireRepoArgs)},
		{name: "milestone-tracks", facts: true, fetcher: fakeFetcher{milestones: tracks}, request: wireCall("milestone_tracks", wireRepoArgs)},
		{name: "authored-activity", facts: true, fetcher: authoredFetcher(counts, nil), request: wireCall("authored_activity", `{"owner":"acme","repo":"widgets",`+wireWindowArgs+`}`)},
		{
			name: "authored-activity-batch", facts: true,
			fetcher: authoredBatchFetcher(map[string]authoredCanned{"acme/widgets": {result: counts}, "ghost/missing": {err: github.ErrRepoNotFound}}),
			request: wireCall("authored_activity_batch", `{"repos":["acme/widgets","ghost/missing"],`+wireWindowArgs+`}`),
		},
		{name: "maintenance-activity", facts: true, fetcher: fakeFetcher{eventsResult: events}, request: wireCall("maintenance_activity", `{"owner":"acme","repo":"widgets",`+wireWindowArgs+`}`)},
		{
			name: "maintenance-activity-batch", facts: true,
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
	for _, tt := range tests {
		saved[tt.name+".json"] = true
		t.Run(tt.name, func(t *testing.T) {
			manifest := tt.manifest
			if manifest == "" {
				manifest = wireBareManifest
			}
			s := startWire(t, wireServer(t, tt.fetcher, manifest))
			if !tt.noHandshake {
				s.handshake()
			}
			reply := s.ask(tt.request)
			s.finish()

			if tt.facts {
				assertFactsAgree(t, reply)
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
			t.Errorf("%s matches no case; delete it", filepath.Join(wireDir, f.Name()))
		}
	}
}

// TestWireIntegralLimitSpelling pins that a whole number written with a decimal
// point means the same as without one: JSON does not distinguish them, and some
// clients write every number that way.
func TestWireIntegralLimitSpelling(t *testing.T) {
	reply := func(limit string) string {
		s := startWire(t, wireServer(t, backlogProjectionFetcher(), backlogProjectionManifest))
		s.handshake()
		got := s.ask(wireCall("backlog_review", `{"owner":"acme","repo":"widgets","limit":`+limit+`}`))
		s.finish()
		assertFactsAgree(t, got)
		return string(got)
	}
	if plain, decimal := reply("2"), reply("2.0"); plain != decimal {
		t.Errorf("limit 2.0 and limit 2 differ: %s", firstDifference(plain, decimal))
	}
}

// assertFactsAgree fails unless the reply is a successful tool result whose text
// block and structured content hold the same facts. Clients read one or the
// other, so a disagreement gives two clients different answers.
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
		t.Fatalf("no saved reply at %s; create it with: %s", path, rewrite)
	}
	if err != nil {
		t.Fatalf("read saved reply: %v", err)
	}
	if got.String() != string(want) {
		t.Errorf("what a client receives has changed from %s\n%s\nIf the change is intended, run this and review the diff: %s",
			path, firstDifference(string(want), got.String()), rewrite)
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
