package main

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// An unreachable server: the bridge logs the cause to stderr, without the token,
// and stdout carries nothing but the protocol.
func TestMCPStdioLogsWhyTheServerIsUnreachable(t *testing.T) {
	down := httptest.NewServer(nil)
	down.Close()
	const token = "orb_abcdefgh_0123456789012345678901234567890123456789012"
	t.Setenv("ORBIT_TOKEN", token)

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	t.Cleanup(func() { os.Stdin, os.Stdout = stdin, stdout })

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- cmdMCP([]string{"stdio", "--endpoint", down.URL}, outW, &stderr)
	}()

	ctx := context.Background()
	var protocol bytes.Buffer
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, &sdk.IOTransport{
		Reader: io.NopCloser(io.TeeReader(outR, &protocol)), Writer: inW,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "list_views", Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("list_views: %v %+v", err, res)
	}
	// Closing the client's end of stdin ends the server.
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Logf("stdio: %v", err)
	}
	_ = outW.Close()
	_ = cs.Close()

	log := stderr.String()
	if !strings.Contains(log, "did not complete") || !strings.Contains(log, "connection refused") {
		t.Errorf("stderr lacks the cause: %q", log)
	}
	if strings.Contains(log, token) {
		t.Errorf("token in stderr: %q", log)
	}
	if strings.Contains(protocol.String(), "connection refused") {
		t.Errorf("cause on stdout: %q", protocol.String())
	}
}
