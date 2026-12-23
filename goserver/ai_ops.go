package beamcore

// AI orchestrator layer: lets an AI agent drive Beam's file API instead of
// touching the filesystem directly. The agent sees a small tool vocabulary
// (ai_tools.go, served over MCP in mcp.go); every tool executes as one HTTP
// call against the local Beam server, so the single-writer model, path
// validation (safeRelPath), size caps and the audit log all stay intact.
//
// The agent process runs on the same device as Beam, so its requests come
// from loopback and Beam already treats it as the device owner
// (auth.go: hasAdmin). No owner token ever crosses into the AI context.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Tunables for the AI surface (not user-facing knobs: internal contract).
const (
	// aiInlineMax caps inline file content moved through one tool call.
	aiInlineMax = 8 << 20
	// aiReadDefault / aiReadMax bound beam_read payloads.
	aiReadDefault = 64 << 10
	aiReadMax     = 4 << 20
	// aiUploadLanes is the parallel piece writer count for uploads.
	aiUploadLanes = 4
	// aiListMax bounds the number of file entries one listing returns.
	aiListMax = 1000
	// aiPieceRetries is the per-piece send retry budget.
	aiPieceRetries = 3
)

// AIError is a non-2xx response from the Beam server.
type AIError struct {
	Op     string
	Status int
	Body   string
}

func (e *AIError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Op, e.Status, e.Body)
}

// isAIStatus reports whether err is an AIError with the given HTTP status.
func isAIStatus(err error, code int) bool {
	var ae *AIError
	return errors.As(err, &ae) && ae.Status == code
}

// AIClient talks to one Beam server over its HTTP API.
type AIClient struct {
	BaseURL string
	HTTP    *http.Client
}

// NewAIClient builds a client for baseURL. A self-signed HTTPS instance is
// accepted only because this client is meant for loopback (same trust model
// as Beam's own health probe).
func NewAIClient(baseURL string) *AIClient {
	c := &AIClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: &http.Client{}}
	if strings.HasPrefix(strings.ToLower(baseURL), "https://") {
		c.HTTP.Transport = &http.Transport{TLSClientConfig: insecureTLSConfig()}
	}
	return c
}

// aiErrText extracts the server's {"error": "..."} message, else raw text.
func aiErrText(raw []byte) string {
	var v struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &v) == nil && v.Error != "" {
		return v.Error
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// doJSON performs a JSON API call and decodes a 200 response into out.
func (c *AIClient) doJSON(ctx context.Context, op, method, path string, body, out interface{}) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return &AIError{Op: op, Status: resp.StatusCode, Body: aiErrText(raw)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: bad response: %w", op, err)
	}
	return nil
}

// getStream opens a GET (200/206 only) and leaves the body to the caller.
func (c *AIClient) getStream(ctx context.Context, op, path string, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		return nil, &AIError{Op: op, Status: resp.StatusCode, Body: aiErrText(raw)}
	}
	return resp, nil
}

// Status returns the public /api/status document.
func (c *AIClient) Status(ctx context.Context) (map[string]interface{}, error) {
	var out map[string]interface{}
	err := c.doJSON(ctx, "beam_status", "GET", "/api/status", nil, &out)
	return out, err
}

// AIList is a filtered /files snapshot.
type AIList struct {
	Files     []fileItem `json:"files"`
	Dirs      []dirJSON  `json:"dirs"`
	Truncated bool       `json:"truncated"`
}

// List returns Beam's file tree filtered by folder prefix and/or a
// case-insensitive substring on the relative path.
func (c *AIClient) List(ctx context.Context, prefix, search string) (*AIList, error) {
	var out AIList
	if err := c.doJSON(ctx, "beam_list", "GET", "/files", nil, &out); err != nil {
		return nil, err
	}
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	search = strings.ToLower(strings.TrimSpace(search))
	match := func(p string) bool {
		if prefix != "" && p != prefix && !strings.HasPrefix(p, prefix+"/") {
			return false
		}
		return search == "" || strings.Contains(strings.ToLower(p), search)
	}
	files := make([]fileItem, 0, len(out.Files))
	for _, f := range out.Files {
		if match(f.Path) {
			files = append(files, f)
		}
	}
	dirs := make([]dirJSON, 0, len(out.Dirs))
	for _, d := range out.Dirs {
		if match(d.Path) {
			dirs = append(dirs, d)
		}
	}
	if len(files) > aiListMax {
		files = files[:aiListMax]
		out.Truncated = true
	}
	return &AIList{Files: files, Dirs: dirs, Truncated: out.Truncated}, nil
}

// AIRead is one ranged file read.
type AIRead struct {
	Path     string `json:"path"`
	Offset   int64  `json:"offset"`
	Size     int64  `json:"size"`
	Encoding string `json:"encoding"` // utf8 | base64
	Content  string `json:"content"`
	EOF      bool   `json:"eof"`
}

// fileSize resolves a file's size via HEAD /download.
func (c *AIClient) fileSize(ctx context.Context, op, name string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, "HEAD", c.BaseURL+"/download?file="+url.QueryEscape(name), nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return 0, &AIError{Op: op, Status: resp.StatusCode, Body: aiErrText(raw)}
	}
	if resp.ContentLength < 0 {
		return 0, fmt.Errorf("%s: server did not report a size", op)
	}
	return resp.ContentLength, nil
}

// Read returns up to limit bytes at offset (text when valid UTF-8, else
// base64) so an agent never has to load a whole file into context.
func (c *AIClient) Read(ctx context.Context, name string, offset, limit int64) (*AIRead, error) {
	raw := name
	name = safeRelPath(name)
	if name == "" {
		return nil, fmt.Errorf("invalid Beam path %q", raw)
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = aiReadDefault
	}
	if limit > aiReadMax {
		limit = aiReadMax
	}
	size, err := c.fileSize(ctx, "beam_read", name)
	if err != nil {
		return nil, err
	}
	res := &AIRead{Path: name, Offset: offset, Size: size, Encoding: "utf8"}
	if offset >= size {
		res.EOF = true
		return res, nil
	}
	end := offset + limit - 1
	if end > size-1 {
		end = size - 1
	}
	resp, err := c.getStream(ctx, "beam_read", "/download?file="+url.QueryEscape(name),
		map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", offset, end)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	chunk, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("beam_read: %w", err)
	}
	if utf8.Valid(chunk) {
		res.Content = string(chunk)
	} else {
		res.Encoding = "base64"
		res.Content = base64.StdEncoding.EncodeToString(chunk)
	}
	res.EOF = end >= size-1
	return res, nil
}

// Download streams one file to dest (created with parents). Returns the
// byte count and the absolute destination path.
func (c *AIClient) Download(ctx context.Context, name, dest string) (int64, string, error) {
	raw := name
	name = safeRelPath(name)
	if name == "" {
		return 0, "", fmt.Errorf("invalid Beam path %q", raw)
	}
	if strings.TrimSpace(dest) == "" {
		return 0, "", errors.New("dest is required")
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.getStream(ctx, "beam_download", "/download?file="+url.QueryEscape(name), nil)
	if err != nil {
		return 0, abs, err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return 0, abs, err
	}
	f, err := os.Create(abs)
	if err != nil {
		return 0, abs, err
	}
	n, cerr := io.Copy(f, resp.Body)
	if err := f.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		return n, abs, cerr
	}
	return n, abs, nil
}

// AIUpload reports one stored upload.
type AIUpload struct {
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Pieces  int      `json:"pieces"`
	Sent    int      `json:"pieces_sent"`
	Resumed bool     `json:"resumed"`
	Extract bool     `json:"extract,omitempty"`
	Sha256  string   `json:"sha256"`
	Saved   []string `json:"saved,omitempty"`
}

// Upload writes size bytes from ra into Beam under name using the verified
// V2 piece protocol (init -> parallel pieces -> complete). Resumes are
// automatic: the server reports missing pieces and only those are sent.
func (c *AIClient) Upload(ctx context.Context, name string, ra io.ReaderAt, size int64, extract bool) (*AIUpload, error) {
	raw := name
	name = safeRelPath(name)
	if name == "" {
		return nil, fmt.Errorf("invalid Beam path %q", raw)
	}
	if size <= 0 {
		return nil, errors.New("empty files are not shareable (size 0)")
	}
	pieceLen := int64(pieceDefault)
	if n := (size + pieceLen - 1) / pieceLen; n > int64(maxSessionPieces) {
		pieceLen = (size + int64(maxSessionPieces) - 1) / int64(maxSessionPieces)
		if pieceLen > int64(pieceMax) {
			pieceLen = int64(pieceMax)
		}
	}
	needN := int((size + pieceLen - 1) / pieceLen)
	hashes := make([]string, needN)
	full := sha256.New()
	buf := make([]byte, pieceLen)
	for i := 0; i < needN; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start := int64(i) * pieceLen
		n := pieceLen
		if start+n > size {
			n = size - start
		}
		if _, err := io.ReadFull(io.NewSectionReader(ra, start, n), buf[:n]); err != nil {
			return nil, fmt.Errorf("read piece %d: %w", i, err)
		}
		full.Write(buf[:n])
		sum := sha256.Sum256(buf[:n])
		hashes[i] = hex.EncodeToString(sum[:])
	}

	uid := randHex(16)
	initBody := map[string]interface{}{
		"uuid": uid, "name": name, "size": size,
		"piece_len": pieceLen, "hashes": hashes,
	}
	if extract {
		initBody["extract"] = true
	}
	var initResp struct {
		Missing []int `json:"missing"`
		Offset  int64 `json:"offset"`
	}
	if err := c.doJSON(ctx, "beam_upload", "POST", "/upload_init", initBody, &initResp); err != nil {
		return nil, err
	}
	toSend := append([]int(nil), initResp.Missing...)
	if len(toSend) == 0 && initResp.Offset < size {
		for i := int(initResp.Offset / pieceLen); i < needN; i++ {
			toSend = append(toSend, i)
		}
	}

	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}
	jobs := make(chan int, len(toSend))
	for _, idx := range toSend {
		jobs <- idx
	}
	close(jobs)
	lanes := aiUploadLanes
	if lanes > len(toSend) {
		lanes = len(toSend)
	}
	for w := 0; w < lanes; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if upCtx.Err() != nil {
					return
				}
				if err := c.sendPiece(upCtx, uid, idx, pieceLen, size, hashes[idx], ra); err != nil {
					setErr(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	var done map[string]interface{}
	if err := c.doJSON(ctx, "beam_upload", "POST", "/upload_complete",
		map[string]interface{}{"id": uid}, &done); err != nil {
		return nil, err
	}
	res := &AIUpload{
		Name: name, Size: size, Pieces: needN, Sent: len(toSend),
		Resumed: len(toSend) < needN, Extract: extract,
		Sha256: hex.EncodeToString(full.Sum(nil)),
	}
	if saved, ok := done["saved"].([]interface{}); ok {
		for _, v := range saved {
			if s, ok := v.(string); ok {
				res.Saved = append(res.Saved, s)
			}
		}
	}
	return res, nil
}

// sendPiece posts one verified piece, retrying transient failures.
func (c *AIClient) sendPiece(ctx context.Context, uid string, index int, pieceLen, size int64, wantHash string, ra io.ReaderAt) error {
	start := int64(index) * pieceLen
	n := pieceLen
	if start+n > size {
		n = size - start
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(ra, start, n), data); err != nil {
		return fmt.Errorf("read piece %d: %w", index, err)
	}
	target := fmt.Sprintf("%s/upload_piece?id=%s&index=%d&hash=%s",
		c.BaseURL, url.QueryEscape(uid), index, wantHash)
	var lastErr error
	for attempt := 1; attempt <= aiPieceRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", target, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = n
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
		} else {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = &AIError{Op: fmt.Sprintf("piece %d", index), Status: resp.StatusCode, Body: aiErrText(raw)}
			if resp.StatusCode == http.StatusConflict {
				break // hash conflict: retrying the same bytes cannot help
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
		}
	}
	return lastErr
}

// Write stores inline content as one file (capped at aiInlineMax).
func (c *AIClient) Write(ctx context.Context, name string, content []byte) (*AIUpload, error) {
	if len(content) == 0 {
		return nil, errors.New("empty content is not shareable (size 0)")
	}
	if len(content) > aiInlineMax {
		return nil, fmt.Errorf("content is %d bytes; inline cap is %d — save it to disk and use beam_upload",
			len(content), aiInlineMax)
	}
	return c.Upload(ctx, name, bytes.NewReader(content), int64(len(content)), false)
}

// Delete removes a file or folder (kind: "file", "dir" or "auto").
func (c *AIClient) Delete(ctx context.Context, target, kind string) (map[string]interface{}, error) {
	raw := target
	target = safeRelPath(target)
	if target == "" {
		return nil, fmt.Errorf("invalid Beam path %q", raw)
	}
	switch kind {
	case "", "auto":
		out, err := c.deleteOne(ctx, "file", target)
		if err == nil {
			return out, nil
		}
		if !isAIStatus(err, http.StatusNotFound) {
			return nil, err
		}
		return c.deleteOne(ctx, "dir", target)
	case "file", "dir":
		return c.deleteOne(ctx, kind, target)
	default:
		return nil, fmt.Errorf("kind must be file, dir or auto")
	}
}

func (c *AIClient) deleteOne(ctx context.Context, kind, target string) (map[string]interface{}, error) {
	var out map[string]interface{}
	err := c.doJSON(ctx, "beam_delete", "POST", "/delete",
		map[string]interface{}{kind: target}, &out)
	return out, err
}

// ZipPreflight reports files/bytes/name for a folder zip without streaming.
func (c *AIClient) ZipPreflight(ctx context.Context, dir string) (map[string]interface{}, error) {
	raw := dir
	dir = safeRelPath(dir)
	if dir == "" {
		return nil, fmt.Errorf("invalid Beam path %q", raw)
	}
	var out map[string]interface{}
	err := c.doJSON(ctx, "beam_zip", "GET",
		"/download_zip?dir="+url.QueryEscape(dir)+"&preflight=1", nil, &out)
	return out, err
}

// ZipDownload streams a folder as a ZIP to dest and returns the absolute
// path and byte count.
func (c *AIClient) ZipDownload(ctx context.Context, dir, dest string) (string, int64, error) {
	raw := dir
	dir = safeRelPath(dir)
	if dir == "" {
		return "", 0, fmt.Errorf("invalid Beam path %q", raw)
	}
	if strings.TrimSpace(dest) == "" {
		dest = filepath.Base(dir) + ".zip"
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		return "", 0, err
	}
	resp, err := c.getStream(ctx, "beam_zip", "/download_zip?dir="+url.QueryEscape(dir), nil)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", 0, err
	}
	f, err := os.Create(abs)
	if err != nil {
		return "", 0, err
	}
	n, cerr := io.Copy(f, resp.Body)
	if err := f.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		return "", n, cerr
	}
	return abs, n, nil
}

// Share indexes a host file/folder and returns its registry entry plus the
// LAN download URL (the local URL is useless to other devices).
func (c *AIClient) Share(ctx context.Context, hostPath string) (map[string]interface{}, error) {
	hostPath = strings.TrimSpace(hostPath)
	if hostPath == "" {
		return nil, errors.New("path is required")
	}
	abs, err := filepath.Abs(hostPath)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := c.doJSON(ctx, "beam_share", "POST", "/api/share",
		map[string]interface{}{"path": abs}, &out); err != nil {
		return nil, err
	}
	out["path"] = abs
	if id, ok := out["id"].(string); ok {
		base := c.BaseURL
		if st, err := c.Status(ctx); err == nil {
			if u, ok := st["url"].(string); ok && u != "" {
				base = strings.TrimRight(u, "/")
			}
		}
		out["share_url"] = base + "/r/" + id
	}
	return out, nil
}

// Unshare removes one registry entry (owner context needs no secret).
func (c *AIClient) Unshare(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("id is required")
	}
	return c.doJSON(ctx, "beam_unshare", "POST", "/api/unshare",
		map[string]interface{}{"id": id}, nil)
}

// Shares lists the live registry entries.
func (c *AIClient) Shares(ctx context.Context) ([]map[string]interface{}, error) {
	var out struct {
		Shares []map[string]interface{} `json:"shares"`
	}
	if err := c.doJSON(ctx, "beam_shares", "GET", "/api/shares", nil, &out); err != nil {
		return nil, err
	}
	return out.Shares, nil
}

// Temp reports the managed folder's path, size and thresholds.
func (c *AIClient) Temp(ctx context.Context) (map[string]interface{}, error) {
	var out map[string]interface{}
	err := c.doJSON(ctx, "beam_temp", "GET", "/api/temp", nil, &out)
	return out, err
}

// Clean wipes the managed temp folder (manual cleanup; frees quota).
func (c *AIClient) Clean(ctx context.Context) (map[string]interface{}, error) {
	var out map[string]interface{}
	err := c.doJSON(ctx, "beam_clean", "POST", "/api/temp/clean",
		map[string]interface{}{}, &out)
	return out, err
}
