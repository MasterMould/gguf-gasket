package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type lanAddress struct {
	Interface string `json:"interface"`
	Address   string `json:"address"`
	Prefix    string `json:"prefix"`
	Label     string `json:"label"`
}

type shareDirectory struct {
	Path   string `json:"path"`
	Models int    `json:"models"`
}

type modelShareStatus struct {
	Running         bool             `json:"running"`
	Directory       string           `json:"directory"`
	Address         string           `json:"address"`
	Prefix          string           `json:"prefix"`
	Port            int              `json:"port"`
	URL             string           `json:"url"`
	StartedAt       string           `json:"started_at"`
	Directories     []shareDirectory `json:"directories"`
	Addresses       []lanAddress     `json:"addresses"`
	ActiveDownloads int64            `json:"active_downloads"`
}

type modelShareManager struct {
	mu              sync.Mutex
	server          *http.Server
	listener        net.Listener
	status          modelShareStatus
	activeDownloads atomic.Int64
}

var gasketModelShare = &modelShareManager{}

func (m *modelShareManager) Status() modelShareStatus {
	m.mu.Lock()
	st := m.status
	m.mu.Unlock()
	st.ActiveDownloads = m.activeDownloads.Load()
	st.Directories = modelShareDirectories()
	st.Addresses = lanIPv4Addresses()
	if st.Port == 0 {
		st.Port = 8765
	}
	if !st.Running {
		st.Directory = defaultShareDirectory(st.Directories)
		if len(st.Addresses) > 0 {
			st.Address = st.Addresses[0].Address
			st.Prefix = st.Addresses[0].Prefix
		}
	}
	return st
}

func (m *modelShareManager) Start(directory, address string, port int) error {
	if port < 1024 || port > 65535 {
		return errors.New("choose a share port from 1024 to 65535")
	}
	root, err := canonicalAllowedShareDirectory(directory)
	if err != nil {
		return err
	}
	lan, ok := findLanAddress(address)
	if !ok {
		return errors.New("choose an active private IPv4 address on this host")
	}
	_, subnet, err := net.ParseCIDR(lan.Prefix)
	if err != nil {
		return errors.New("could not determine the selected LAN subnet")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(lan.Address, fmt.Sprint(port)))
	if err != nil {
		return fmt.Errorf("cannot listen on %s:%d: %w", lan.Address, port, err)
	}

	fileHandler := newReadOnlyModelHandler(root, subnet, &m.activeDownloads)
	srv := &http.Server{
		Handler:           fileHandler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	m.mu.Lock()
	if m.server != nil {
		m.mu.Unlock()
		listener.Close()
		return errors.New("model sharing is already running")
	}
	started := time.Now()
	m.server, m.listener = srv, listener
	m.status = modelShareStatus{
		Running: true, Directory: root, Address: lan.Address, Prefix: lan.Prefix,
		Port: port, URL: fmt.Sprintf("http://%s", net.JoinHostPort(lan.Address, fmt.Sprint(port))),
		StartedAt: started.Format(time.RFC3339),
	}
	m.mu.Unlock()

	go func() {
		err := srv.Serve(listener)
		m.mu.Lock()
		if m.server == srv {
			m.server, m.listener = nil, nil
			m.status = modelShareStatus{}
		}
		m.mu.Unlock()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "model share stopped: %v\n", err)
		}
	}()
	return nil
}

func (m *modelShareManager) Stop() error {
	m.mu.Lock()
	srv := m.server
	m.mu.Unlock()
	if srv == nil {
		return errors.New("model sharing is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := srv.Shutdown(ctx)
	m.mu.Lock()
	if m.server == srv {
		m.server, m.listener = nil, nil
		m.status = modelShareStatus{}
	}
	m.mu.Unlock()
	return err
}

func modelShareDirectories() []shareDirectory {
	counts := map[string]int{}
	for _, model := range scanModels(loadPaths().ModelSearchDirs) {
		root, err := filepath.EvalSymlinks(expandHome(model.Dir))
		if err != nil {
			continue
		}
		root, err = filepath.Abs(root)
		if err == nil {
			counts[filepath.Clean(root)]++
		}
	}
	out := make([]shareDirectory, 0, len(counts))
	for p, n := range counts {
		out = append(out, shareDirectory{Path: p, Models: n})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Path) < strings.ToLower(out[j].Path) })
	return out
}

func defaultShareDirectory(dirs []shareDirectory) string {
	preferred := filepath.Clean("/home/first/ai_stack/models")
	for _, d := range dirs {
		if d.Path == preferred {
			return d.Path
		}
	}
	if len(dirs) > 0 {
		return dirs[0].Path
	}
	return ""
}

func canonicalAllowedShareDirectory(requested string) (string, error) {
	requested = strings.TrimSpace(expandHome(requested))
	if requested == "" {
		return "", errors.New("choose a folder containing GGUF models")
	}
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", errors.New("the selected model folder cannot be opened")
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", errors.New("the selected model folder path is invalid")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("the selected path is not a folder")
	}
	for _, d := range modelShareDirectories() {
		if filepath.Clean(d.Path) == filepath.Clean(resolved) {
			return filepath.Clean(resolved), nil
		}
	}
	return "", errors.New("choose a folder listed as containing discovered GGUF models")
}

func lanIPv4Addresses() []lanAddress {
	interfaces, err := net.Interfaces()
	if err != nil {
		return []lanAddress{}
	}
	out := []lanAddress{}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || virtualInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil || !ipNet.IP.IsPrivate() || ipNet.IP.IsLoopback() {
				continue
			}
			ip := ipNet.IP.To4().String()
			prefix := ipNet.String()
			out = append(out, lanAddress{Interface: iface.Name, Address: ip, Prefix: prefix, Label: iface.Name + " — " + prefix})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Interface+out[i].Address < out[j].Interface+out[j].Address })
	return out
}

func virtualInterface(name string) bool {
	for _, prefix := range []string{"docker", "veth", "br-", "virbr", "tailscale", "tun", "tap", "wg"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func findLanAddress(address string) (lanAddress, bool) {
	for _, candidate := range lanIPv4Addresses() {
		if candidate.Address == address {
			return candidate, true
		}
	}
	return lanAddress{}, false
}

type modelShareFileHandler struct {
	root   string
	subnet *net.IPNet
	active *atomic.Int64
}

var modelDirectoryPage = template.Must(template.New("models").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex,nofollow"><title>{{.Title}}</title><style>body{font:16px system-ui,sans-serif;max-width:1000px;margin:2rem auto;padding:0 1rem;color:#20242a}h1{font-size:1.4rem}p{color:#59636e}table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.55rem;border-bottom:1px solid #ddd}td.size{white-space:nowrap;text-align:right}a{color:#075da8;overflow-wrap:anywhere}</style></head><body><h1>{{.Title}}</h1><p>Read-only model folder. Files can be downloaded; changes and uploads are disabled.</p><table><thead><tr><th>Name</th><th>Size</th><th>Modified</th></tr></thead><tbody>{{range .Entries}}<tr><td><a href="{{.Href}}">{{.Name}}</a></td><td class="size">{{.Size}}</td><td>{{.Modified}}</td></tr>{{else}}<tr><td colspan="3">This folder is empty.</td></tr>{{end}}</tbody></table></body></html>`))

type modelDirectoryEntry struct {
	Name     string
	Href     string
	Size     string
	Modified string
}

func newReadOnlyModelHandler(root string, subnet *net.IPNet, active *atomic.Int64) http.Handler {
	return modelShareFileHandler{root: root, subnet: subnet, active: active}
}

func (h modelShareFileHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "read-only share", http.StatusMethodNotAllowed)
		return
	}
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !h.subnet.Contains(net.ParseIP(remote)) {
		http.Error(w, "LAN clients only", http.StatusForbidden)
		return
	}
	clean := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	rel := strings.TrimPrefix(clean, "/")
	for _, part := range strings.Split(rel, "/") {
		if strings.HasPrefix(part, ".") {
			http.NotFound(w, r)
			return
		}
	}
	full := filepath.Join(h.root, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil || !withinDirectory(h.root, resolved) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(resolved)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if info.IsDir() {
		h.serveDirectory(w, r, resolved, rel)
		return
	}
	f, err := os.Open(resolved)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+strconvQuote(filepath.Base(resolved)))
	// ServeContent streams from the file and supports byte ranges. A stable
	// validator lets clients safely resume an interrupted large model download.
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", fmt.Sprintf("\"%x-%x\"", info.Size(), info.ModTime().UnixNano()))
	if r.Method == http.MethodGet && h.active != nil {
		h.active.Add(1)
		defer h.active.Add(-1)
	}
	http.ServeContent(w, r, filepath.Base(resolved), info.ModTime(), f)
}

func (h modelShareFileHandler) serveDirectory(w http.ResponseWriter, r *http.Request, dir, rel string) {
	items, err := os.ReadDir(dir)
	if err != nil {
		http.Error(w, "cannot read folder", http.StatusForbidden)
		return
	}
	entries := make([]modelDirectoryEntry, 0, len(items))
	base := "/" + strings.TrimSuffix(rel, "/")
	if rel == "" {
		base = ""
	}
	if rel != "" {
		entries = append(entries, modelDirectoryEntry{Name: "..", Href: path.Dir(base) + "/", Size: "—"})
	}
	for _, item := range items {
		name := item.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, err := item.Info()
		if err != nil {
			continue
		}
		href := base + "/" + urlPathSegment(name)
		size := humanSize(info.Size())
		if item.IsDir() {
			href += "/"
			size = "folder"
		}
		entries = append(entries, modelDirectoryEntry{Name: name, Href: href, Size: size, Modified: info.ModTime().Format("2006-01-02 15:04")})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = modelDirectoryPage.Execute(w, map[string]any{"Title": filepath.Base(dir), "Entries": entries})
}

func withinDirectory(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func urlPathSegment(value string) string {
	return (&url.URL{Path: value}).EscapedPath()
}

func strconvQuote(value string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": value})
}

func (h *Handler) modelShareStatus(w http.ResponseWriter, r *http.Request) {
	wire(w, http.StatusOK, gasketModelShare.Status())
}

func (h *Handler) modelShareStart(w http.ResponseWriter, r *http.Request) {
	if !requireLocalBrowserOrigin(w, r) {
		return
	}
	var req struct {
		Directory string `json:"directory"`
		Address   string `json:"address"`
		Port      int    `json:"port"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		errJSON(w, http.StatusBadRequest, "invalid share settings")
		return
	}
	if err := gasketModelShare.Start(req.Directory, req.Address, req.Port); err != nil {
		errJSON(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	wire(w, http.StatusOK, gasketModelShare.Status())
}

func (h *Handler) modelShareStop(w http.ResponseWriter, r *http.Request) {
	if !requireLocalBrowserOrigin(w, r) {
		return
	}
	if err := gasketModelShare.Stop(); err != nil {
		errJSON(w, http.StatusConflict, err.Error())
		return
	}
	wire(w, http.StatusOK, gasketModelShare.Status())
}

// Gasket's control API is loopback-only. Reject browser requests whose origin is
// another site, including DNS-rebinding hosts, before performing host actions.
func requireLocalBrowserOrigin(w http.ResponseWriter, r *http.Request) bool {
	originValue := strings.TrimSpace(r.Header.Get("Origin"))
	if originValue == "" {
		return true // local non-browser clients do not send Origin
	}
	origin, err := url.Parse(originValue)
	if err != nil || origin.Scheme != "http" || origin.Host != r.Host {
		errJSON(w, http.StatusForbidden, "cross-origin control request rejected")
		return false
	}
	host := strings.ToLower(origin.Hostname())
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		errJSON(w, http.StatusForbidden, "control requests must come from localhost")
		return false
	}
	return true
}
