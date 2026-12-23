package beamcore

// Cross-device layer for the AI tools: find other Beam servers on the local
// network and send files straight to them (e.g. a phone running Beam). This
// is deliberately client-side only: nothing about the wire protocol changes.
// Discovery probes Beam's existing /health + /api/status on the fixed LAN
// port, and sending reuses the same verified upload the local tools use —
// the receiving Beam just sees an ordinary guest upload from this device.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Discovery tunables (vars so tests can shrink them).
var (
	aiDiscoverPort     = 2004 // Beam's fixed LAN port; other devices listen there
	aiDiscoverWorkers  = 64
	aiProbeTimeout     = 600 * time.Millisecond
	aiDiscoverCacheTTL = 10 * time.Second
)

// AIDevice is one Beam server found on the network.
type AIDevice struct {
	Name    string `json:"name"` // "Beam", or "Phone" when the peer reports a phone build
	IP      string `json:"ip"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Version string `json:"version,omitempty"`
	SSID    string `json:"ssid,omitempty"`
	IsPhone bool   `json:"is_phone,omitempty"`
}

// In-memory discovery cache (no side files, like everything else in Beam).
var (
	discoverMu     sync.Mutex
	discoverAt     time.Time
	discoverOwn    string
	discoverPort   int
	discoverCached []AIDevice
)

func resetDiscoverCache() {
	discoverMu.Lock()
	discoverAt = time.Time{}
	discoverOwn = ""
	discoverPort = 0
	discoverCached = nil
	discoverMu.Unlock()
}

// DiscoverDevices finds other Beam servers reachable from this device:
// ARP neighbors first, then beam.local/beam name answers, then a bounded
// concurrent /health sweep of the local /24(s) on the Beam port. The device
// this process serves (loopback/LAN self) is excluded. Results are cached
// in memory for aiDiscoverCacheTTL unless force is set.
func (s *AIServer) DiscoverDevices(ctx context.Context, force bool) ([]AIDevice, error) {
	own := strings.TrimRight(s.Client.BaseURL, "/")
	if !force {
		discoverMu.Lock()
		if discoverOwn == own && discoverPort == aiDiscoverPort &&
			!discoverAt.IsZero() && time.Since(discoverAt) < aiDiscoverCacheTTL {
			out := append([]AIDevice{}, discoverCached...)
			discoverMu.Unlock()
			return out, nil
		}
		discoverMu.Unlock()
	}
	devs := scanBeamDevices(ctx, discoverCandidateIPs(), aiDiscoverPort)
	out := make([]AIDevice, 0, len(devs))
	for _, d := range devs {
		if s.isSelfDevice(d) {
			continue
		}
		out = append(out, d)
	}
	sortDevices(out)
	discoverMu.Lock()
	discoverAt = time.Now()
	discoverOwn = own
	discoverPort = aiDiscoverPort
	discoverCached = append([]AIDevice{}, out...)
	discoverMu.Unlock()
	return out, nil
}

func (s *AIServer) isSelfDevice(d AIDevice) bool {
	own := strings.TrimRight(s.Client.BaseURL, "/")
	if strings.EqualFold(d.URL, own) {
		return true
	}
	if u, err := url.Parse(own); err == nil && u.Hostname() != "" &&
		strings.EqualFold(u.Hostname(), d.IP) {
		port := aiDiscoverPort
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err == nil {
				port = n
			}
		}
		if port == d.Port {
			return true
		}
	}
	if d.Port != ServerPort {
		return false
	}
	if d.IP == currentLANIP() {
		return true
	}
	for _, ip := range GetLANIPs() {
		if ip == d.IP {
			return true
		}
	}
	return false
}

// scanBeamDevices probes each host on port and returns the Beam servers
// among them (sorted). Hosts may be IPs or resolvable names.
func scanBeamDevices(ctx context.Context, hosts []string, port int) []AIDevice {
	out := []AIDevice{}
	if len(hosts) == 0 {
		return out
	}
	workers := aiDiscoverWorkers
	if workers > len(hosts) {
		workers = len(hosts)
	}
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan string)
	results := make(chan AIDevice, len(hosts))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for host := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if dev, ok := probeBeamAt(ctx, host, port); ok {
					results <- dev
				}
			}
		}()
	}
	go func() {
	sent:
		for _, h := range hosts {
			select {
			case jobs <- h:
			case <-ctx.Done():
				break sent
			}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	for dev := range results {
		out = append(out, dev)
	}
	sortDevices(out)
	return out
}

func sortDevices(devs []AIDevice) {
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].IP != devs[j].IP {
			return deviceIPLess(devs[i].IP, devs[j].IP)
		}
		return devs[i].Port < devs[j].Port
	})
}

func deviceIPLess(a, b string) bool {
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia != nil && ib != nil {
		return ia.String() < ib.String()
	}
	return a < b
}

// discoverCandidateIPs builds the probe list: ARP neighbors, name answers
// for beam.local/beam, and every address in the local /24(s) (the subnet
// sweep is what actually finds a phone — ARP alone misses quiet hosts).
func discoverCandidateIPs() []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(ipStr string) {
		ip := net.ParseIP(strings.TrimSpace(ipStr))
		if ip == nil {
			return
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() || v4.IsMulticast() {
			return
		}
		s := v4.String()
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	// Name hints in parallel (bounded lookups; a miss costs nothing more).
	nameCh := make(chan string, 8)
	var nameWg sync.WaitGroup
	for _, name := range []string{mdnsName, "beam"} {
		nameWg.Add(1)
		go func(n string) {
			defer nameWg.Done()
			for _, ip := range lookupHostBounded(n) {
				nameCh <- ip
			}
		}(name)
	}
	go func() {
		nameWg.Wait()
		close(nameCh)
	}()
	for ip := range nameCh {
		add(ip)
	}

	for _, ip := range detectClients() {
		add(ip)
	}

	seeds := []string{currentLANIP(), gatewayIP(), PhoneLanIP()}
	seeds = append(seeds, GetLANIPs()...)
	prefixes := map[string]bool{}
	for _, seed := range seeds {
		add(seed)
		if p := aiSubnetPrefix(seed); p != "" {
			prefixes[p] = true
		}
	}
	list := make([]string, 0, len(prefixes))
	for p := range prefixes {
		list = append(list, p)
	}
	sort.Strings(list)
	for _, p := range list {
		for i := 1; i <= 254; i++ {
			add(p + "." + strconv.Itoa(i))
		}
	}
	return out
}

// aiSubnetPrefix returns the /24 of an IPv4 string ("a.b.c") or "".
func aiSubnetPrefix(ipStr string) string {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return ""
	}
	v4 := ip.To4()
	if v4 == nil {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", v4[0], v4[1], v4[2])
}

// probeBeamAt tries http then https for a Beam server at host:port.
func probeBeamAt(ctx context.Context, host string, port int) (AIDevice, bool) {
	for _, scheme := range []string{"http", "https"} {
		if ctx.Err() != nil {
			return AIDevice{}, false
		}
		base := scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
		if dev, ok := probeBeamURL(ctx, base); ok {
			return dev, true
		}
	}
	return AIDevice{}, false
}

// probeBeamURL verifies base is a Beam server (/health {"ok":true}) and
// enriches the result from /api/status (best effort).
func probeBeamURL(ctx context.Context, base string) (AIDevice, bool) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return AIDevice{}, false
	}
	port := aiDiscoverPort
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return AIDevice{}, false
		}
		port = n
	}
	client := &http.Client{}
	if u.Scheme == "https" {
		client.Transport = &http.Transport{TLSClientConfig: insecureTLSConfig()}
	}
	hctx, cancel := context.WithTimeout(ctx, aiProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, "GET", base+"/health", nil)
	if err != nil {
		return AIDevice{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return AIDevice{}, false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return AIDevice{}, false
	}
	var health struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(body, &health) != nil || !health.OK {
		return AIDevice{}, false
	}
	dev := AIDevice{Name: "Beam", IP: u.Hostname(), Port: port, URL: base}
	sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
	defer scancel()
	if st, err := NewAIClient(base).Status(sctx); err == nil {
		if v, ok := st["version"].(string); ok {
			dev.Version = v
		}
		if v, ok := st["ssid"].(string); ok {
			dev.SSID = v
		}
		if b, ok := st["is_phone"].(bool); ok && b {
			dev.IsPhone = true
			dev.Name = "Phone"
		}
	}
	return dev, true
}

// formatDevices renders a device list for error messages.
func formatDevices(devs []AIDevice) string {
	if len(devs) == 0 {
		return "none found"
	}
	parts := make([]string, 0, len(devs))
	for _, d := range devs {
		parts = append(parts, d.Name+" ("+d.URL+")")
	}
	return strings.Join(parts, ", ")
}

// resolveDevice turns a user/AI device selector into a verified Beam URL.
// Accepted: a full URL, host[:port] (IP or beam.local), the shorthand
// "phone", or a name returned by beam_discover (matched exactly, then by
// substring, against name/ssid/ip/url).
func (s *AIServer) resolveDevice(ctx context.Context, selector string) (AIDevice, error) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return AIDevice{}, fmt.Errorf("device is required (call beam_discover to list devices, or pass a URL/IP)")
	}
	if strings.Contains(sel, "://") {
		if dev, ok := probeBeamURL(ctx, sel); ok {
			return dev, nil
		}
		return AIDevice{}, fmt.Errorf("%q is not a reachable Beam server (is Beam running there, on the same network?)", sel)
	}
	if strings.EqualFold(sel, "phone") {
		devs, err := s.DiscoverDevices(ctx, false)
		if err != nil {
			return AIDevice{}, err
		}
		var phones []AIDevice
		for _, d := range devs {
			if d.IsPhone {
				phones = append(phones, d)
			}
		}
		if len(phones) == 1 {
			return phones[0], nil
		}
		if len(phones) == 0 {
			return AIDevice{}, fmt.Errorf("no phone Beam found (discovered: %s)", formatDevices(devs))
		}
		return AIDevice{}, fmt.Errorf("multiple phones found (%s) — pick one by URL/IP", formatDevices(phones))
	}
	if net.ParseIP(sel) != nil || strings.Contains(sel, ".") || strings.Contains(sel, ":") {
		host, port := sel, aiDiscoverPort
		if h, p, err := net.SplitHostPort(sel); err == nil {
			host = h
			n, cerr := strconv.Atoi(p)
			if cerr != nil || n < 1 || n > 65535 {
				return AIDevice{}, fmt.Errorf("invalid port in device %q", sel)
			}
			port = n
		}
		if dev, ok := probeBeamAt(ctx, host, port); ok {
			return dev, nil
		}
		return AIDevice{}, fmt.Errorf("%q is not a reachable Beam server (is Beam running there, on the same network?)", sel)
	}
	devs, err := s.DiscoverDevices(ctx, false)
	if err != nil {
		return AIDevice{}, err
	}
	match := func(d AIDevice, exact bool) bool {
		fields := []string{d.Name, d.SSID, d.IP, d.URL, d.IP + ":" + strconv.Itoa(d.Port)}
		for _, f := range fields {
			if f == "" {
				continue
			}
			if exact && strings.EqualFold(f, sel) {
				return true
			}
			if !exact && strings.Contains(strings.ToLower(f), strings.ToLower(sel)) {
				return true
			}
		}
		return false
	}
	for _, exact := range []bool{true, false} {
		var hits []AIDevice
		for _, d := range devs {
			if match(d, exact) {
				hits = append(hits, d)
			}
		}
		if len(hits) == 1 {
			return hits[0], nil
		}
		if len(hits) > 1 {
			return AIDevice{}, fmt.Errorf("device %q is ambiguous (%s) — pick one by URL/IP", sel, formatDevices(hits))
		}
	}
	return AIDevice{}, fmt.Errorf("no Beam device matching %q (discovered: %s)", sel, formatDevices(devs))
}

// AISendResult reports one cross-device send.
type AISendResult struct {
	Device  AIDevice `json:"device"`
	Files   []string `json:"files"`
	Bytes   int64    `json:"bytes"`
	Count   int      `json:"count"`
	Skipped int      `json:"skipped,omitempty"`
}

type aiSendItem struct {
	src  string
	dst  string
	size int64
}

// SendToDevice uploads a local file or folder directly to another Beam
// device. Folders keep their structure under destPath (or the folder's own
// name). Empty and non-regular files inside a folder are skipped (Beam does
// not store zero-byte files); the skip count is reported. extract unpacks a
// single .zip on the target after upload.
func (s *AIServer) SendToDevice(ctx context.Context, deviceSel, localPath, destPath string, extract bool) (*AISendResult, error) {
	localPath = strings.TrimSpace(localPath)
	if localPath == "" {
		return nil, fmt.Errorf("local_path is required")
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	destPath = strings.Trim(strings.TrimSpace(destPath), "/")

	var items []aiSendItem
	skipped := 0
	if st.IsDir() {
		if extract {
			return nil, fmt.Errorf("extract only applies to a single .zip file, not a folder")
		}
		prefix := destPath
		if prefix == "" {
			prefix = filepath.Base(abs)
		}
		werr := filepath.WalkDir(abs, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				skipped++
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Size() == 0 {
				skipped++
				return nil
			}
			rel, err := filepath.Rel(abs, p)
			if err != nil {
				return err
			}
			items = append(items, aiSendItem{src: p, dst: prefix + "/" + filepath.ToSlash(rel), size: info.Size()})
			return nil
		})
		if werr != nil {
			return nil, werr
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("no regular non-empty files found under %s", abs)
		}
	} else {
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file or folder", abs)
		}
		dst := destPath
		if dst == "" {
			dst = filepath.Base(abs)
		}
		if extract && !strings.HasSuffix(strings.ToLower(dst), ".zip") {
			return nil, fmt.Errorf("extract requires a .zip file (target name %q)", dst)
		}
		items = []aiSendItem{{src: abs, dst: dst, size: st.Size()}}
	}

	dev, err := s.resolveDevice(ctx, deviceSel)
	if err != nil {
		return nil, err
	}
	target := NewAIClient(dev.URL)
	res := &AISendResult{Device: dev, Skipped: skipped}
	for _, it := range items {
		f, err := os.Open(it.src)
		if err != nil {
			return nil, err
		}
		up, uerr := target.Upload(ctx, it.dst, f, it.size, extract)
		f.Close()
		if uerr != nil {
			return nil, fmt.Errorf("send %s to %s: %w", it.src, dev.URL, uerr)
		}
		if len(up.Saved) > 0 {
			res.Files = append(res.Files, up.Saved...)
		} else {
			res.Files = append(res.Files, it.dst)
		}
		res.Bytes += it.size
		res.Count++
	}
	return res, nil
}
