package beamcore

// AI tool contract: one registry of named tools with JSON schemas, shared by
// the MCP server (mcp.go) and any future CLI. Each tool is a thin, typed
// wrapper over AIClient (ai_ops.go) — no business logic lives here.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AITool is one callable operation exposed to an AI agent.
type AITool struct {
	Name        string
	Description string
	InputSchema map[string]interface{}
	Handler     func(ctx context.Context, args map[string]interface{}) (interface{}, error)
}

// AIServer exposes Beam's file operations as AI tools.
type AIServer struct {
	Client *AIClient
	Tools  []AITool

	index map[string]*AITool
}

// Schema building blocks (JSON Schema subset understood by MCP clients).
func aiObjSchema(props map[string]interface{}, required ...string) map[string]interface{} {
	req := make([]string, 0, len(required))
	req = append(req, required...)
	return map[string]interface{}{
		"type":       "object",
		"properties": props,
		"required":   req,
	}
}

func aiStr(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": desc}
}

func aiInt(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "integer", "description": desc}
}

func aiBool(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "boolean", "description": desc}
}

func aiEnum(desc string, values ...string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": desc, "enum": values}
}

// NewAIServer wires the tool registry to one Beam server URL.
func NewAIServer(baseURL string) *AIServer {
	s := &AIServer{Client: NewAIClient(baseURL)}
	s.Tools = []AITool{
		{
			Name: "beam_status",
			Description: "Show Beam server status: local URL, shared folder path, version, clients, " +
				"idle countdown and limits. Start here to discover the environment.",
			InputSchema: aiObjSchema(map[string]interface{}{}),
			Handler: func(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
				return s.Client.Status(ctx)
			},
		},
		{
			Name: "beam_list",
			Description: "List files and folders managed by Beam, optionally filtered by folder " +
				"prefix or a case-insensitive search substring.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path":   aiStr("Optional folder prefix, e.g. \"Docs/2026\" (empty lists everything)."),
				"search": aiStr("Optional case-insensitive substring filter on the relative path."),
			}),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.Client.List(ctx, jStr(args, "path"), jStr(args, "search"))
			},
		},
		{
			Name: "beam_read",
			Description: "Read a file from Beam (UTF-8 text, or base64 when the bytes are binary). " +
				"Use offset/limit for large files instead of reading everything.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path":   aiStr("Relative file path inside Beam, e.g. \"Docs/report.txt\"."),
				"offset": aiInt("Byte offset to start from (default 0)."),
				"limit":  aiInt("Maximum bytes to return (default 65536, max 4194304)."),
			}, "path"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.Client.Read(ctx, jStr(args, "path"), jInt(args, "offset", 0), jInt(args, "limit", 0))
			},
		},
		{
			Name: "beam_download",
			Description: "Download a file from Beam to a local path on this device " +
				"(parent folders are created).",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path": aiStr("Relative file path inside Beam."),
				"dest": aiStr("Local destination path (absolute or relative to the MCP server's working directory)."),
			}, "path", "dest"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				n, abs, err := s.Client.Download(ctx, jStr(args, "path"), jStr(args, "dest"))
				if err != nil {
					return nil, err
				}
				return map[string]interface{}{"path": abs, "bytes": n}, nil
			},
		},
		{
			Name: "beam_write",
			Description: "Write inline content as a new file inside Beam " +
				"(verified upload, folders are created as needed; 8 MiB cap).",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path":    aiStr("Relative target path inside Beam, e.g. \"notes/summary.md\"."),
				"content": aiStr("Full file content (UTF-8 text)."),
			}, "path", "content"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.Client.Write(ctx, jStr(args, "path"), []byte(jStr(args, "content")))
			},
		},
		{
			Name: "beam_upload",
			Description: "Upload a local file into Beam (resumable verified pieces; any size). " +
				"Set extract=true for a .zip so the server unpacks it into the tree after upload.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"local_path": aiStr("Path of the file to read on this device."),
				"path":       aiStr("Target relative path inside Beam (default: the file's base name)."),
				"extract":    aiBool("Extract the uploaded .zip into the tree after completion."),
			}, "local_path"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				local := strings.TrimSpace(jStr(args, "local_path"))
				if local == "" {
					return nil, errors.New("local_path is required")
				}
				f, err := os.Open(local)
				if err != nil {
					return nil, err
				}
				defer f.Close()
				st, err := f.Stat()
				if err != nil {
					return nil, err
				}
				if !st.Mode().IsRegular() {
					return nil, errors.New("local_path must be a regular file (upload folders file by file)")
				}
				name := jStr(args, "path")
				if strings.TrimSpace(name) == "" {
					name = filepath.Base(local)
				}
				return s.Client.Upload(ctx, name, f, st.Size(), jBool(args, "extract"))
			},
		},
		{
			Name: "beam_discover",
			Description: "Find other Beam servers on this network (e.g. a phone running Beam): " +
				"returns each device's URL, IP, version and whether it is a phone. Cached a few " +
				"seconds; set force=true to rescan. Call this before beam_send_to when you only " +
				"know the target by roughly.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"force": aiBool("Rescan instead of using the cached result."),
			}),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.DiscoverDevices(ctx, jBool(args, "force"))
			},
		},
		{
			Name: "beam_send_to",
			Description: "Send a local file or folder directly to another Beam device on the network " +
				"(e.g. a phone running Beam). device accepts a URL or IP[:port] (from beam_discover), " +
				"a hostname like beam.local, the shorthand \"phone\", or a discovered device name. " +
				"Files land in the target's Beam folder; folders keep their structure. " +
				"extract=true unpacks a single .zip on the target.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"device":     aiStr("Target Beam device: URL, IP[:port], beam.local, \"phone\", or a name from beam_discover."),
				"local_path": aiStr("Local file or folder on this device to send."),
				"path":       aiStr("Target path/prefix inside the target's Beam (default: the file/folder name)."),
				"extract":    aiBool("Extract a single uploaded .zip on the target after sending."),
			}, "device", "local_path"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.SendToDevice(ctx, jStr(args, "device"), jStr(args, "local_path"), jStr(args, "path"), jBool(args, "extract"))
			},
		},
		{
			Name:        "beam_delete",
			Description: "Delete a file or folder from Beam. kind=auto (default) detects which one it is.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path": aiStr("Relative path inside Beam."),
				"kind": aiEnum("What to delete: auto, file or dir.", "auto", "file", "dir"),
			}, "path"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.Client.Delete(ctx, jStr(args, "path"), jStr(args, "kind"))
			},
		},
		{
			Name: "beam_zip",
			Description: "Zip a Beam folder: preflight=true reports files/bytes/name without streaming; " +
				"otherwise the ZIP is written to dest on this device.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"dir":       aiStr("Relative folder path inside Beam."),
				"dest":      aiStr("Local destination .zip path (default: <folder>.zip in the working directory)."),
				"preflight": aiBool("Only report what the archive would contain."),
			}, "dir"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				if jBool(args, "preflight") {
					return s.Client.ZipPreflight(ctx, jStr(args, "dir"))
				}
				abs, n, err := s.Client.ZipDownload(ctx, jStr(args, "dir"), jStr(args, "dest"))
				if err != nil {
					return nil, err
				}
				return map[string]interface{}{"path": abs, "bytes": n}, nil
			},
		},
		{
			Name:        "beam_share",
			Description: "Share a host file or folder by path: registers it and returns the LAN download URL.",
			InputSchema: aiObjSchema(map[string]interface{}{
				"path": aiStr("Absolute (or working-directory relative) host path to share."),
			}, "path"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				return s.Client.Share(ctx, jStr(args, "path"))
			},
		},
		{
			Name:        "beam_unshare",
			Description: "Remove one shared entry by id (and its managed bytes when they live in Beam's temp folder).",
			InputSchema: aiObjSchema(map[string]interface{}{
				"id": aiStr("Share id returned by beam_share or beam_shares."),
			}, "id"),
			Handler: func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
				if err := s.Client.Unshare(ctx, jStr(args, "id")); err != nil {
					return nil, err
				}
				return map[string]interface{}{"ok": true}, nil
			},
		},
		{
			Name:        "beam_shares",
			Description: "List the live shared entries (id, name, kind, size, owner, availability).",
			InputSchema: aiObjSchema(map[string]interface{}{}),
			Handler: func(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
				return s.Client.Shares(ctx)
			},
		},
		{
			Name:        "beam_temp",
			Description: "Report Beam's managed folder: path, current size, warning threshold and hard quota.",
			InputSchema: aiObjSchema(map[string]interface{}{}),
			Handler: func(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
				return s.Client.Temp(ctx)
			},
		},
		{
			Name:        "beam_clean",
			Description: "Wipe Beam's managed temp folder (all shared/uploaded files) and report freed bytes.",
			InputSchema: aiObjSchema(map[string]interface{}{}),
			Handler: func(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
				return s.Client.Clean(ctx)
			},
		},
	}
	s.index = make(map[string]*AITool, len(s.Tools))
	for i := range s.Tools {
		s.index[s.Tools[i].Name] = &s.Tools[i]
	}
	return s
}

// ToolSpecs returns the MCP tools/list payload.
func (s *AIServer) ToolSpecs() []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(s.Tools))
	for _, t := range s.Tools {
		out = append(out, map[string]interface{}{
			"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema,
		})
	}
	return out
}

// CallTool runs one tool by name with decoded arguments.
func (s *AIServer) CallTool(ctx context.Context, name string, args map[string]interface{}) (interface{}, error) {
	t := s.index[name]
	if t == nil {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	return t.Handler(ctx, args)
}
