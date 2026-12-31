package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/jakewan/overstory/internal/server"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// serveEnv, when set, makes the test binary run main instead of the tests, so a
// test can drive the real program as a separate process without building it.
const serveEnv = "OVERSTORY_TEST_SERVE"

func TestMain(m *testing.M) {
	if os.Getenv(serveEnv) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// TestProgramWritesOnlyProtocolToStdout runs the program as a client does, over
// its real stdin and stdout: every line it writes must be a reply, since one stray
// print breaks every client, and it must exit cleanly. The tool call fails for
// want of the gh CLI, so it reaches the real credential lookup and stops before
// any network access. internal/server's wire tests pin the replies' content and
// watch for prints from the tools' successful paths.
func TestProgramWritesOnlyProtocolToStdout(t *testing.T) {
	// The deadline kills the program, which ends any read still waiting on it.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0])
	// A bare environment keeps the developer's own manifests and credentials out,
	// and with no PATH the program cannot find gh.
	home := t.TempDir()
	cmd.Env = []string{serveEnv + "=1", "HOME=" + home, "XDG_CONFIG_HOME=" + home}
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("open stdout: %v", err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatalf("start program: %v", err)
	}

	out := bufio.NewReader(stdout)
	for id, exchange := range []struct {
		// want is text the reply must contain.
		send, want string
	}{
		{`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`, `"serverInfo"`},
		{`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, `"tools"`},
		{`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"backlog_review","arguments":{"owner":"acme","repo":"widgets"}}}`, "gh CLI not found"},
	} {
		if _, err = io.WriteString(stdin, exchange.send+"\n"); err != nil {
			t.Fatalf("send request %d: %v", id, err)
		}
		line, readErr := out.ReadBytes('\n')
		if readErr != nil {
			t.Fatalf("read reply %d: %v", id, readErr)
		}
		var reply struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      *int            `json:"id"`
			Result  json.RawMessage `json:"result"`
		}
		if err = json.Unmarshal(line, &reply); err != nil {
			t.Fatalf("stdout line is not a protocol message: %v\n%s", err, line)
		}
		if reply.JSONRPC != "2.0" || reply.ID == nil || *reply.ID != id || reply.Result == nil {
			t.Fatalf("stdout line is not a result for request %d: %s", id, line)
		}
		if !bytes.Contains(line, []byte(exchange.want)) {
			t.Errorf("reply %d does not contain %q: %s", id, exchange.want, line)
		}
	}

	if err = stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	rest, err := io.ReadAll(out)
	if err != nil {
		t.Fatalf("read remaining stdout: %v", err)
	}
	if len(rest) != 0 {
		t.Errorf("program wrote more than its replies to stdout: %s", rest)
	}
	if err = cmd.Wait(); err != nil {
		t.Errorf("program did not exit cleanly after its client disconnected: %v", err)
	}
}

// nopWriteCloser adapts an io.Writer to io.WriteCloser for IOTransport, whose
// Writer field requires a Close the test never needs to act on.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// TestRunReturnsNilOnPeerDisconnect asserts the server treats a client
// disconnecting (the input stream reaching EOF with traffic in flight) as a
// normal end-of-session, not an error — so the process exits 0 rather than
// reporting routine shutdown as a failure. The pipe stands in for stdin.
func TestRunReturnsNilOnPeerDisconnect(t *testing.T) {
	ctx := context.Background()
	pr, pw := io.Pipe()
	// pr has no OS handle to leak, but closing what we open keeps the test's
	// resource handling symmetric with its explicit pw.Close below.
	t.Cleanup(func() {
		if err := pr.Close(); err != nil {
			t.Errorf("close pipe reader: %v", err)
		}
	})
	transport := &mcp.IOTransport{Reader: pr, Writer: nopWriteCloser{io.Discard}}

	srv := server.New()

	done := make(chan error, 1)
	go func() { done <- run(ctx, srv, transport) }()

	handshake := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n"
	if _, err := io.WriteString(pw, handshake); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	if err := pw.Close(); err != nil { // peer disconnects (EOF) mid-traffic
		t.Fatalf("close pipe: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run() after peer disconnect = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not return after peer disconnect")
	}
}

// TestIsCleanShutdown pins which session-end errors count as routine shutdown
// (swallowed) versus genuine failures (propagated). The server-closing wire
// error is matched by its JSON-RPC code rather than message text so an SDK
// upgrade that rewords the message does not silently regress the exit status.
func TestIsCleanShutdown(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, true},
		{"eof", io.EOF, true},
		{"wrapped eof", fmt.Errorf("read: %w", io.EOF), true},
		{"server closing", &jsonrpc.Error{Code: codeServerClosing, Message: "server is closing"}, true},
		{"wrapped server closing", fmt.Errorf("run: %w", &jsonrpc.Error{Code: codeServerClosing, Message: "server is closing"}), true},
		{"internal wire error", &jsonrpc.Error{Code: -32603, Message: "internal error"}, false},
		{"generic error", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCleanShutdown(tt.err); got != tt.want {
				t.Errorf("isCleanShutdown(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
