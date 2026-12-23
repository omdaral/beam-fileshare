package beamcore

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func aiTestPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// secondBeamDevice boots another in-process Beam "device" (same globals, so
// its shared folder is the test one — the client protocol under test is the
// cross-device part).
func secondBeamDevice(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(Route))
	t.Cleanup(ts.Close)
	return ts
}

func seedDiscoverCache(own string, devs []AIDevice) {
	discoverMu.Lock()
	discoverAt = time.Now()
	discoverOwn = own
	discoverPort = aiDiscoverPort
	discoverCached = append([]AIDevice{}, devs...)
	discoverMu.Unlock()
}

func TestDiscoverScanAndProbe(t *testing.T) {
	_ = newAITestServer(t)
	ts2 := secondBeamDevice(t)

	devs := scanBeamDevices(context.Background(), []string{"127.0.0.1"}, aiTestPort(t, ts2.URL))
	if len(devs) != 1 {
		t.Fatalf("scan = %v", devs)
	}
	d := devs[0]
	if d.URL != ts2.URL || d.IP != "127.0.0.1" || d.Name != "Beam" || d.Version != AppVersion {
		t.Fatalf("device = %+v", d)
	}
	if d.IsPhone {
		t.Fatalf("desktop test server reported as phone: %+v", d)
	}

	// A closed port yields an empty (non-nil) result, not an error.
	closed := secondBeamDevice(t)
	closedPort := aiTestPort(t, closed.URL)
	closed.Close()
	if devs := scanBeamDevices(context.Background(), []string{"127.0.0.1"}, closedPort); len(devs) != 0 {
		t.Fatalf("closed-port scan = %v", devs)
	}

	if got := aiSubnetPrefix("192.168.1.23"); got != "192.168.1" {
		t.Fatalf("prefix = %q", got)
	}
	if got := aiSubnetPrefix("::1"); got != "" {
		t.Fatalf("v6 prefix = %q", got)
	}
	if got := aiSubnetPrefix("junk"); got != "" {
		t.Fatalf("junk prefix = %q", got)
	}
}

func TestDiscoverCandidateIPsShape(t *testing.T) {
	setupTestEnv(t)
	for _, ip := range discoverCandidateIPs() {
		parsed := net.ParseIP(ip)
		if parsed == nil || parsed.To4() == nil {
			t.Fatalf("candidate %q is not IPv4", ip)
		}
		if parsed.IsLoopback() {
			t.Fatalf("candidate %q is loopback", ip)
		}
	}
}

func TestSendToDeviceFileAndFolder(t *testing.T) {
	srv := newAITestServer(t)
	ts2 := secondBeamDevice(t)
	ctx := context.Background()

	// Single file by explicit URL.
	local := filepath.Join(t.TempDir(), "hello.txt")
	content := "straight to the other device\n"
	if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := srv.SendToDevice(ctx, ts2.URL, local, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Device.URL != ts2.URL || res.Count != 1 || res.Bytes != int64(len(content)) ||
		len(res.Files) != 1 || res.Files[0] != "hello.txt" {
		t.Fatalf("send = %+v", res)
	}
	if got := readBeamFile(t, "hello.txt"); string(got) != content {
		t.Fatalf("target content = %q", got)
	}

	// Explicit target path.
	res, err = srv.SendToDevice(ctx, ts2.URL, local, "inbox/note.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files[0] != "inbox/note.txt" {
		t.Fatalf("send deep = %+v", res)
	}
	if got := readBeamFile(t, "inbox/note.txt"); string(got) != content {
		t.Fatalf("deep content = %q", got)
	}

	// Folder: structure kept, empty files skipped and counted.
	dir := filepath.Join(t.TempDir(), "bundle")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("BB"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = srv.SendToDevice(ctx, ts2.URL, dir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Count != 2 || res.Skipped != 1 || res.Bytes != 3 {
		t.Fatalf("folder send = %+v", res)
	}
	if len(res.Files) != 2 || res.Files[0] != "bundle/a.txt" || res.Files[1] != "bundle/sub/b.txt" {
		t.Fatalf("folder files = %v", res.Files)
	}
	if got := readBeamFile(t, "bundle/sub/b.txt"); string(got) != "BB" {
		t.Fatalf("folder content = %q", got)
	}

	// extract requires a .zip target.
	if _, err := srv.SendToDevice(ctx, ts2.URL, local, "", true); err == nil ||
		!strings.Contains(err.Error(), "extract requires") {
		t.Fatalf("extract .txt err = %v", err)
	}

	// An unreachable explicit device is a clear error, not a silent scan.
	closed := secondBeamDevice(t)
	closedURL := closed.URL
	closed.Close()
	if _, err := srv.SendToDevice(ctx, closedURL, local, "", false); err == nil ||
		!strings.Contains(err.Error(), "not a reachable Beam server") {
		t.Fatalf("closed device err = %v", err)
	}
}

func TestDiscoverToolAndPhoneShorthand(t *testing.T) {
	srv := newAITestServer(t)
	ts2 := secondBeamDevice(t)
	defer resetDiscoverCache()

	phone := AIDevice{
		Name: "Phone", IP: "127.0.0.1", Port: aiTestPort(t, ts2.URL),
		URL: ts2.URL, Version: AppVersion, IsPhone: true,
	}
	seedDiscoverCache(srv.Client.BaseURL, []AIDevice{phone})

	devs := callTool(t, srv, "beam_discover", nil).([]AIDevice)
	if len(devs) != 1 || !devs[0].IsPhone || devs[0].URL != ts2.URL {
		t.Fatalf("discover = %+v", devs)
	}

	local := filepath.Join(t.TempDir(), "to-phone.txt")
	if err := os.WriteFile(local, []byte("for the phone"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := callTool(t, srv, "beam_send_to", map[string]interface{}{
		"device": "phone", "local_path": local,
	}).(*AISendResult)
	if !res.Device.IsPhone || res.Files[0] != "to-phone.txt" {
		t.Fatalf("phone send = %+v", res)
	}
	if got := readBeamFile(t, "to-phone.txt"); string(got) != "for the phone" {
		t.Fatalf("phone content = %q", got)
	}

	// Unknown name: error lists what discovery actually found.
	if _, err := srv.CallTool(context.Background(), "beam_send_to", map[string]interface{}{
		"device": "tablet", "local_path": local,
	}); err == nil || !strings.Contains(err.Error(), `no Beam device matching "tablet"`) {
		t.Fatalf("unknown device err = %v", err)
	}

	// Ambiguous name: two devices both called Beam must not guess.
	seedDiscoverCache(srv.Client.BaseURL, []AIDevice{
		{Name: "Beam", IP: "127.0.0.1", Port: aiTestPort(t, ts2.URL), URL: ts2.URL},
		{Name: "Beam", IP: "127.0.0.1", Port: aiTestPort(t, srv.Client.BaseURL), URL: srv.Client.BaseURL},
	})
	if _, err := srv.CallTool(context.Background(), "beam_send_to", map[string]interface{}{
		"device": "Beam", "local_path": local,
	}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous err = %v", err)
	}
}
