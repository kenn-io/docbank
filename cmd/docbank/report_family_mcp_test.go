package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/report"
)

type familyMCP struct {
	connection net.Conn
	reader     *bufio.Reader
	nextID     int
	shutdown   func()
}

func startFamilyMCP(t *testing.T) *familyMCP {
	t.Helper()
	return startWorkflowMCP(t, mcp.ServerOptions{AllowReportWrites: true, AllowExportWrites: true})
}

func startWorkflowMCP(t *testing.T, options mcp.ServerOptions) *familyMCP {
	t.Helper()
	return startWorkflowMCPServer(t, mcp.NewServerWithOptions(options))
}

func startWorkflowMCPServer(t *testing.T, server *mcp.Server) *familyMCP {
	t.Helper()
	serverPipe, clientPipe := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mcp.ServeStdio(ctx, server, serverPipe, serverPipe, nil) }()
	client := &familyMCP{connection: clientPipe, reader: bufio.NewReader(clientPipe)}
	client.shutdown = sync.OnceFunc(func() {
		cancel()
		require.NoError(t, clientPipe.Close())
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(packagetest.DaemonShutdownTimeout):
			require.Fail(t, "MCP server did not shut down")
		}
	})
	t.Cleanup(client.shutdown)
	return client
}

func (c *familyMCP) stop(t *testing.T) {
	t.Helper()
	c.shutdown()
}

func (c *familyMCP) call(t *testing.T, name string, args any) jsontext.Value {
	t.Helper()
	structured, problem := c.exchange(t, name, args)
	require.Empty(t, problem, string(problem))
	require.NotEmpty(t, structured)
	return structured
}

func (c *familyMCP) exchange(t *testing.T, name string, args any) (jsontext.Value, jsontext.Value) {
	t.Helper()
	c.nextID++
	request := map[string]any{
		"jsonrpc": "2.0", "id": c.nextID, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args, "_meta": map[string]any{
			sdkmcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion,
			sdkmcp.MetaKeyClientCapabilities: map[string]any{},
		}},
	}
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	// A tool call may take as long as the machine needs, so the exchange sets no deadline. The
	// server closes the pipe when it stops or when the test's context ends, and that ends a
	// blocked write or read here.
	_, err = c.connection.Write(append(encoded, '\n'))
	require.NoError(t, err)
	line, err := c.reader.ReadBytes('\n')
	require.NoError(t, err)
	var response struct {
		ID     int            `json:"id"`
		Error  jsontext.Value `json:"error"`
		Result struct {
			Structured jsontext.Value `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(line, &response))
	require.Equal(t, c.nextID, response.ID)
	return response.Result.Structured, response.Error
}

func (c *familyMCP) captureReport(t *testing.T, request report.Request) familyReportObservation {
	t.Helper()
	raw := c.call(t, "create_report", map[string]any{"request": request})
	var receipt struct {
		ID    string `json:"report_id"`
		State string `json:"state"`
	}
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Equal(t, "complete", receipt.State, string(raw))
	summary := c.reportSummary(t, receipt.ID)
	packet := filepath.Join(t.TempDir(), "report.zip")
	c.downloadReport(t, receipt.ID, packet)
	return familyReportObservation{summary: summary, packet: packet}
}

func (c *familyMCP) reportSummary(t *testing.T, id string) report.Summary {
	t.Helper()
	var output struct {
		Summary report.Summary `json:"summary"`
	}
	raw := c.call(t, "get_report_summary", map[string]any{"report_id": id})
	require.NoError(t, json.Unmarshal(raw, &output))
	require.Equal(t, id, output.Summary.ID, string(raw))
	return output.Summary
}

func (c *familyMCP) downloadReport(t *testing.T, id, path string) {
	t.Helper()
	raw := c.call(t, "download_report", map[string]any{
		"report_id": id, "destination_path": path,
	})
	var result struct {
		State string `json:"state"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Equal(t, "published", result.State, string(raw))
}
