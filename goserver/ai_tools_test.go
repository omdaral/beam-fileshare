package beamcore

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// newAITestServer boots a real Beam HTTP server (in-process Route over
// httptest) and wraps it in the AI tool server, so the tests exercise the
// exact same path an MCP client takes.
func newAITestServer(t *testing.T) *AIServer {
	t.Helper()
	setupTestEnv(t)
	ts := httptest.NewServer(http.HandlerFunc(Route))
	t.Cleanup(ts.Close)
	return NewAIServer(ts.URL)
}

func callTool(t *testing.T, srv *AIServer, name string, args map[string]interface{}) interface{} {
	t.Helper()
	res, err := srv.CallTool(context.Background(), name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func readBeamFile(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(SharedDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAIToolsWriteReadListDelete(t *testing.T) {
	srv := newAITestServer(t)

	content := "hello from the AI orchestrator\n"
	up := callTool(t, srv, "beam_write", map[string]interface{}{
		"path": "ai/notes.txt", "content": content,
	}).(*AIUpload)
	if len(up.Saved) != 1 || up.Saved[0] != "ai/notes.txt" {
		t.Fatalf("saved = %v", up.Saved)
	}
	if got := readBeamFile(t, "ai/notes.txt"); string(got) != content {
		t.Fatalf("disk content = %q", got)
	}

	// Full read.
	rd := callTool(t, srv, "beam_read", map[string]interface{}{"path": "ai/notes.txt"}).(*AIRead)
	if rd.Content != content || !rd.EOF || rd.Encoding != "utf8" {
		t.Fatalf("read = %+v", rd)
	}
	// Ranged read: "hello " is 6 bytes, so offset 6 yields "from".
	rd = callTool(t, srv, "beam_read", map[string]interface{}{
		"path": "ai/notes.txt", "offset": 6, "limit": 4,
	}).(*AIRead)
	if rd.Content != "from" || rd.EOF {
		t.Fatalf("range read = %+v", rd)
	}

	// Listing by prefix and by search.
	ls := callTool(t, srv, "beam_list", map[string]interface{}{"path": "ai"}).(*AIList)
	if len(ls.Files) != 1 || ls.Files[0].Path != "ai/notes.txt" || len(ls.Dirs) != 1 {
		t.Fatalf("list = %+v", ls)
	}
	ls = callTool(t, srv, "beam_list", map[string]interface{}{"search": "NOTES"}).(*AIList)
	if len(ls.Files) != 1 {
		t.Fatalf("search list = %+v", ls)
	}

	// Traversal is rejected by the same validation as every other Beam path.
	if _, err := srv.CallTool(context.Background(), "beam_write", map[string]interface{}{
		"path": "../escape.txt", "content": "nope",
	}); err == nil {
		t.Fatal("traversal path was accepted")
	}

	del := callTool(t, srv, "beam_delete", map[string]interface{}{"path": "ai"}).(map[string]interface{})
	if del["ok"] != true {
		t.Fatalf("delete = %v", del)
	}
	if _, err := os.Stat(filepath.Join(SharedDir, "ai")); !os.IsNotExist(err) {
		t.Fatalf("folder still exists: %v", err)
	}
}

func TestAIToolsUploadMultipieceAndDownload(t *testing.T) {
	srv := newAITestServer(t)

	// 9 MiB forces three 4 MiB pieces under the default piece size.
	data := make([]byte, 9<<20+123)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	local := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatal(err)
	}

	up := callTool(t, srv, "beam_upload", map[string]interface{}{
		"local_path": local, "path": "ai/big.bin",
	}).(*AIUpload)
	if up.Pieces != 3 || up.Sent != 3 || up.Resumed {
		t.Fatalf("upload = %+v", up)
	}
	sum := sha256.Sum256(data)
	if up.Sha256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 = %s", up.Sha256)
	}
	if got := readBeamFile(t, "ai/big.bin"); !bytes.Equal(got, data) {
		t.Fatal("uploaded bytes differ")
	}

	// Ranged read across a piece boundary (binary content comes back
	// base64, text stays text).
	off := int64(4<<20) - 5
	rd := callTool(t, srv, "beam_read", map[string]interface{}{
		"path": "ai/big.bin", "offset": off, "limit": 10,
	}).(*AIRead)
	var gotChunk []byte
	if rd.Encoding == "base64" {
		dec, derr := base64.StdEncoding.DecodeString(rd.Content)
		if derr != nil {
			t.Fatal(derr)
		}
		gotChunk = dec
	} else {
		gotChunk = []byte(rd.Content)
	}
	if !bytes.Equal(gotChunk, data[off:off+10]) {
		t.Fatalf("boundary read = %q (%s)", rd.Content, rd.Encoding)
	}

	// Download back to disk.
	dest := filepath.Join(t.TempDir(), "sub", "out.bin")
	dl := callTool(t, srv, "beam_download", map[string]interface{}{
		"path": "ai/big.bin", "dest": dest,
	}).(map[string]interface{})
	if dl["bytes"].(int64) != int64(len(data)) {
		t.Fatalf("download = %v", dl)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("downloaded bytes differ: %v", err)
	}
}

func TestAIToolsZipShareTemp(t *testing.T) {
	srv := newAITestServer(t)

	callTool(t, srv, "beam_write", map[string]interface{}{"path": "docs/a.txt", "content": "a"})
	callTool(t, srv, "beam_write", map[string]interface{}{"path": "docs/sub/b.txt", "content": "b"})

	pf := callTool(t, srv, "beam_zip", map[string]interface{}{
		"dir": "docs", "preflight": true,
	}).(map[string]interface{})
	if pf["files"].(float64) != 2 || pf["name"].(string) != "docs.zip" {
		t.Fatalf("preflight = %v", pf)
	}

	dest := filepath.Join(t.TempDir(), "docs.zip")
	z := callTool(t, srv, "beam_zip", map[string]interface{}{"dir": "docs", "dest": dest}).(map[string]interface{})
	if z["bytes"].(int64) <= 0 {
		t.Fatalf("zip = %v", z)
	}
	zr, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, f := range zr.File {
		if !f.FileInfo().IsDir() {
			files++
		}
	}
	zr.Close()
	if files != 2 {
		t.Fatalf("zip entries = %d", files)
	}

	// Share a host file, list it, then unshare it.
	hostFile := filepath.Join(t.TempDir(), "host.txt")
	if err := os.WriteFile(hostFile, []byte("shared bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := callTool(t, srv, "beam_share", map[string]interface{}{"path": hostFile}).(map[string]interface{})
	id, _ := sh["id"].(string)
	if id == "" || sh["share_url"] == "" {
		t.Fatalf("share = %v", sh)
	}
	shares := callTool(t, srv, "beam_shares", nil).([]map[string]interface{})
	found := false
	for _, e := range shares {
		if e["id"] == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("share %s not listed: %v", id, shares)
	}
	callTool(t, srv, "beam_unshare", map[string]interface{}{"id": id})
	for _, e := range callTool(t, srv, "beam_shares", nil).([]map[string]interface{}) {
		if e["id"] == id {
			t.Fatalf("share %s still listed after unshare", id)
		}
	}

	// Temp folder reporting + cleanup.
	tp := callTool(t, srv, "beam_temp", nil).(map[string]interface{})
	if tp["path"].(string) != SharedDir {
		t.Fatalf("temp = %v", tp)
	}
	cl := callTool(t, srv, "beam_clean", nil).(map[string]interface{})
	if cl["ok"] != true {
		t.Fatalf("clean = %v", cl)
	}
}

func TestMCPStdioProtocol(t *testing.T) {
	srv := newAITestServer(t)

	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, msg := range []map[string]interface{}{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]interface{}{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]interface{}{},
			"clientInfo":      map[string]interface{}{"name": "test", "version": "0"},
		}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]interface{}{
			"name": "beam_status", "arguments": map[string]interface{}{},
		}},
		{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]interface{}{
			"name": "beam_read", "arguments": map[string]interface{}{"path": "missing.txt"},
		}},
		{"jsonrpc": "2.0", "id": 5, "method": "ping"},
		{"jsonrpc": "2.0", "id": 6, "method": "nope"},
	} {
		if err := enc.Encode(msg); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	if err := RunMCPStdio(&in, &out, srv); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var resps []map[string]interface{}
	for {
		var m map[string]interface{}
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		resps = append(resps, m)
	}
	// The notification produces no response: 6 requests, 6 responses.
	if len(resps) != 6 {
		t.Fatalf("responses = %d: %v", len(resps), resps)
	}
	if id := resps[0]["id"].(float64); id != 1 {
		t.Fatalf("first id = %v", id)
	}
	init := resps[0]["result"].(map[string]interface{})
	if init["protocolVersion"] != "2025-06-18" {
		t.Fatalf("init = %v", init)
	}
	if si := init["serverInfo"].(map[string]interface{}); si["name"] != "beam" {
		t.Fatalf("serverInfo = %v", si)
	}
	tools := resps[1]["result"].(map[string]interface{})["tools"].([]interface{})
	if len(tools) != len(srv.Tools) {
		t.Fatalf("tools = %d", len(tools))
	}
	// Successful tool call: text content with the status JSON.
	okRes := resps[2]["result"].(map[string]interface{})
	if okRes["isError"] != nil {
		t.Fatalf("status call = %v", okRes)
	}
	content := okRes["content"].([]interface{})[0].(map[string]interface{})
	if content["type"] != "text" || content["text"] == "" {
		t.Fatalf("content = %v", content)
	}
	// Failed tool call: protocol-level success, isError content.
	badRes := resps[3]["result"].(map[string]interface{})
	if badRes["isError"] != true {
		t.Fatalf("missing-file call = %v", badRes)
	}
	// Unknown method: JSON-RPC error.
	if e := resps[5]["error"].(map[string]interface{}); e["code"].(float64) != -32601 {
		t.Fatalf("error = %v", e)
	}
}
