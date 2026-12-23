package beamcore

// Minimal MCP (Model Context Protocol) server over stdio: JSON-RPC 2.0
// messages, tools only, stdlib-only by design (same policy as the rest of
// Beam). Any MCP client (Claude Desktop, opencode, Cursor, ...) can spawn
// `Beam --mcp` and drive Beam's file tools.
//
// Stdout is the protocol channel: the caller must keep it clean (main.go
// redirects all engine chatter to stderr in MCP mode).

import (
	"context"
	"encoding/json"
	"io"
	"strings"
)

const (
	// mcpProtocolVersion is the fallback when a client sends none.
	mcpProtocolVersion = "2025-06-18"
	mcpServerName      = "beam"
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

// RunMCPStdio serves MCP requests from in until EOF (the client closing the
// pipe ends the session). One request is handled at a time and responses are
// written to out as newline-delimited JSON.
func RunMCPStdio(in io.Reader, out io.Writer, srv *AIServer) error {
	dec := json.NewDecoder(in)
	enc := json.NewEncoder(out)
	for {
		var req mcpRequest
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		resp, ok := mcpDispatch(srv, &req)
		if !ok {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
}

// mcpDispatch handles one message. ok=false means "no response" (a
// notification, per JSON-RPC: requests without an id are never answered).
func mcpDispatch(srv *AIServer, req *mcpRequest) (*mcpResponse, bool) {
	notification := len(req.ID) == 0 || string(req.ID) == "null"
	resp := &mcpResponse{JSONRPC: "2.0", ID: req.ID}

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := strings.TrimSpace(p.ProtocolVersion)
		if ver == "" {
			ver = mcpProtocolVersion
		}
		resp.Result = map[string]interface{}{
			"protocolVersion": ver,
			"capabilities": map[string]interface{}{
				"tools": map[string]interface{}{"listChanged": false},
			},
			"serverInfo": map[string]interface{}{"name": mcpServerName, "version": AppVersion},
			"instructions": "Beam local file sharing. Use the beam_* tools to list, read, write, " +
				"upload, download, zip, share and clean the files Beam manages on this device. " +
				"Use beam_discover then beam_send_to to send files directly to another Beam device " +
				"on the network (e.g. a phone running Beam).",
		}
	case "ping":
		resp.Result = map[string]interface{}{}
	case "tools/list":
		resp.Result = map[string]interface{}{"tools": srv.ToolSpecs()}
	case "tools/call":
		var p struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &mcpError{Code: -32602, Message: "invalid params: " + err.Error()}
			break
		}
		res, err := srv.CallTool(context.Background(), p.Name, p.Arguments)
		if err != nil {
			resp.Result = mcpToolError(err.Error())
			break
		}
		txt, merr := json.MarshalIndent(res, "", "  ")
		if merr != nil {
			resp.Result = mcpToolError(merr.Error())
			break
		}
		resp.Result = map[string]interface{}{
			"content": []map[string]interface{}{{"type": "text", "text": string(txt)}},
		}
	default:
		if notification {
			return nil, false
		}
		resp.Error = &mcpError{Code: -32601, Message: "method not found: " + req.Method}
	}
	if notification {
		return nil, false
	}
	return resp, true
}

// mcpToolError is the MCP result shape for a failed tool call (the protocol
// itself stays successful; the model sees isError and the message).
func mcpToolError(msg string) map[string]interface{} {
	return map[string]interface{}{
		"content": []map[string]interface{}{{"type": "text", "text": msg}},
		"isError": true,
	}
}
