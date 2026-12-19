package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Handler holds shared dependencies for all HTTP handlers.
type Handler struct{ store *Store }

// ── wire helpers ──────────────────────────────────────────────────────────────

func wire(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	wire(w, code, map[string]string{"error": msg})
}

// ── Config CRUD ───────────────────────────────────────────────────────────────

func (h *Handler) listFiles(w http.ResponseWriter, r *http.Request) {
	names, err := h.store.List()
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if names == nil {
		names = []string{}
	}
	wire(w, 200, names)
}

func (h *Handler) getFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	f, err := h.store.Read(name)
	if err != nil {
		errJSON(w, 404, "not found: "+name)
		return
	}
	wire(w, 200, f)
}

func (h *Handler) createFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		Template string `json:"template"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	name := sanitiseName(req.Name)
	if name == "" {
		errJSON(w, 400, "invalid name")
		return
	}
	if h.store.Exists(name) {
		errJSON(w, 409, "already exists")
		return
	}
	f := templateFile(name, req.Template)
	if err := h.store.Write(name, f); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 201, map[string]string{"name": name})
}

func (h *Handler) updateFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var f IniFile
	if json.NewDecoder(r.Body).Decode(&f) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	f.Name = name
	if err := h.store.Write(name, f); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 200, map[string]string{"name": name})
}

func (h *Handler) deleteFile(w http.ResponseWriter, r *http.Request) {
	if err := h.store.Delete(r.PathValue("name")); err != nil {
		errJSON(w, 404, "not found")
		return
	}
	wire(w, 200, map[string]string{"deleted": r.PathValue("name")})
}

// ── Models ────────────────────────────────────────────────────────────────────

func (h *Handler) listModels(w http.ResponseWriter, r *http.Request) {
	cfg := loadPaths()
	models := scanModels(cfg.ModelSearchDirs)
	if models == nil {
		models = []ModelInfo{}
	}
	wire(w, 200, models)
}

func (h *Handler) listBinaries(w http.ResponseWriter, r *http.Request) {
	cfg := loadPaths()
	bins := scanBinaries(cfg.BinarySearchDirs)
	if bins == nil {
		bins = []BinaryInfo{}
	}
	wire(w, 200, bins)
}

// listServerDevices reports the device names understood by the selected llama-server.
func (h *Handler) listServerDevices(w http.ResponseWriter, r *http.Request) {
	bin := loadGasketState().Binary
	if bin == "" {
		bin = findBinary()
	}
	if bin == "" {
		errJSON(w, http.StatusUnprocessableEntity, "No llama-server binary found. Configure one in Paths first.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--list-devices").CombinedOutput()
	if err != nil {
		wire(w, http.StatusOK, map[string]any{"binary": bin, "devices": []string{}, "available": false, "message": strings.TrimSpace(string(out))})
		return
	}
	type deviceInfo struct {
		Name    string `json:"name"`
		Details string `json:"details"`
	}
	devices := []deviceInfo{}
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Available devices") || trimmed == "(none)" {
			continue
		}
		if strings.Contains(trimmed, ":") {
			parts := strings.SplitN(trimmed, ":", 2)
			name := strings.TrimSpace(parts[0])
			if name != "" {
				devices = append(devices, deviceInfo{Name: name, Details: strings.TrimSpace(parts[1])})
			}
		}
	}
	wire(w, http.StatusOK, map[string]any{"binary": bin, "devices": devices, "available": true})
}

// ── Paths ─────────────────────────────────────────────────────────────────────

func (h *Handler) getPaths(w http.ResponseWriter, r *http.Request) {
	wire(w, 200, loadPaths())
}

func (h *Handler) putPaths(w http.ResponseWriter, r *http.Request) {
	var cfg PathsConfig
	if json.NewDecoder(r.Body).Decode(&cfg) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	if err := savePaths(cfg); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 200, map[string]string{"saved": pathsFile()})
}

// ── Shared state ──────────────────────────────────────────────────────────────

func (h *Handler) getState(w http.ResponseWriter, r *http.Request) { wire(w, 200, loadGasketState()) }
func (h *Handler) putState(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Model  *string `json:"model"`
		Config *string `json:"config"`
		Binary *string `json:"binary"`
		Port   *string `json:"port"`
		Router *bool   `json:"router"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&patch) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	st := loadGasketState()
	if patch.Model != nil {
		st.Model = *patch.Model
	}
	if patch.Config != nil {
		st.Config = *patch.Config
	}
	if patch.Binary != nil {
		st.Binary = *patch.Binary
	}
	if patch.Port != nil {
		st.Port = *patch.Port
	}
	if patch.Router != nil {
		st.Router = *patch.Router
	}
	if err := saveGasketState(st); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 200, st)
}

// ── Settings ──────────────────────────────────────────────────────────────────

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	wire(w, 200, loadGasketSettings())
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	var s GasketSettings
	if json.NewDecoder(r.Body).Decode(&s) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	if err := saveGasketSettings(s); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 200, s)
}

// ── Arc GPU ───────────────────────────────────────────────────────────────────

func (h *Handler) arcStatus(w http.ResponseWriter, r *http.Request) {
	wire(w, 200, queryArcStatus())
}

// POST /api/arc/fix — runs arc_quick_fix via arc_check.sh
func (h *Handler) arcFix(w http.ResponseWriter, r *http.Request) {
	lib := filepath.Join(filepath.Dir(os.Args[0]), "..", "lib", "arc_check.sh")
	if _, err := os.Stat(lib); err != nil {
		// Try relative to binary for standalone use
		exe, _ := os.Executable()
		lib = filepath.Join(filepath.Dir(exe), "arc_check.sh")
	}
	if _, err := os.Stat(lib); err != nil {
		errJSON(w, 404, "arc_check.sh not found")
		return
	}
	out, err := exec.Command("bash", "-c",
		fmt.Sprintf("source '%s' && arc_quick_fix", lib)).CombinedOutput()
	wire(w, 200, map[string]string{"output": string(out), "error": errStr(err)})
}

// ── llama-server lifecycle ────────────────────────────────────────────────────

func (h *Handler) serverStatusHandler(w http.ResponseWriter, r *http.Request) {
	wire(w, 200, serverStatus())
}

func (h *Handler) serverStart(w http.ResponseWriter, r *http.Request) {
	var req ServerStartReq
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	if serverStatus().Running {
		errJSON(w, 409, "server already running")
		return
	}
	if req.Router && strings.TrimSpace(req.DraftModel) != "" {
		errJSON(w, http.StatusUnprocessableEntity, "A speculative draft is tied to one target model. Start single-model mode to use a target and draft pair.")
		return
	}

	bin := req.Binary
	if bin == "" {
		bin = loadGasketState().Binary
	}
	if bin == "" {
		bin = findBinary()
	}
	if bin == "" {
		errJSON(w, 422, "no llama-server binary found — configure in Paths tab")
		return
	}
	if req.Router && !supportsRouterMode(bin) {
		errJSON(w, 422, "This llama-server does not advertise router mode (--models-dir). Update the binary or start a single-model server.")
		return
	}

	model := req.Model
	if req.Router {
		model = ""
	} else if model == "" {
		model = loadGasketState().Model
	}
	if model == "" && !req.Router {
		errJSON(w, 422, "no model selected — pick one in the Models tab")
		return
	}

	args := []string{}
	if req.Router {
		if req.ModelsDir != "" {
			args = append(args, "--models-dir", expandHome(req.ModelsDir))
		}
	} else {
		args = append(args, "--model", model)
	}
	if req.Config != "" {
		if f, err := h.store.Read(req.Config); err == nil {
			args = append(args, iniToArgs(f)...)
		}
	}
	// Dedicated controls come after the selected INI so explicit choices win.
	if v := strings.TrimSpace(req.Device); v != "" {
		args = append(args, "--device", v)
	}
	if v := strings.TrimSpace(req.GPULayers); v != "" {
		args = append(args, "--n-gpu-layers", v)
	}
	if v := strings.TrimSpace(req.ContextSize); v != "" {
		args = append(args, "--ctx-size", v)
	}
	if v := strings.TrimSpace(req.BatchSize); v != "" {
		args = append(args, "--batch-size", v)
	}
	if v := strings.TrimSpace(req.Host); v != "" {
		args = append(args, "--host", v)
	}
	switch strings.ToLower(strings.TrimSpace(req.FlashAttn)) {
	case "on":
		args = append(args, "--flash-attn", "on")
	case "off":
		args = append(args, "--flash-attn", "off")
	}
	if req.Jinja {
		args = append(args, "--jinja")
	}
	if draft := strings.TrimSpace(req.DraftModel); draft != "" {
		args = append(args, "--model-draft", expandHome(draft))
		mode := strings.TrimSpace(req.SpecType)
		if mode == "" {
			mode = "draft-dflash"
		}
		args = append(args, "--spec-type", mode)
		if max := strings.TrimSpace(req.DraftMax); max != "" {
			args = append(args, "--spec-draft-n-max", max)
		}
	}

	port := req.Port
	if port == "" {
		port = loadGasketState().Port
	}
	if port == "" {
		port = "8080"
	}
	hasPort := false
	for _, a := range args {
		if a == "--port" {
			hasPort = true
			break
		}
	}
	if !hasPort {
		args = append(args, "--port", port)
	}
	hasHost := false
	for _, a := range args {
		if a == "--host" {
			hasHost = true
			break
		}
	}
	if !hasHost {
		args = append(args, "--host", "127.0.0.1")
	}
	if req.Extra != "" {
		for _, p := range strings.Fields(req.Extra) {
			args = append(args, p)
		}
	}

	logF, err := os.OpenFile(serverLogFile(),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		errJSON(w, 500, "cannot open log: "+err.Error())
		return
	}
	fmt.Fprintf(logF, "gguf-gasket launch: binary=%q router=%t model=%q device=%q gpu_layers=%q context=%q batch=%q host=%q flash_attn=%q jinja=%t draft_model=%t spec_type=%q\n",
		bin, req.Router, model, req.Device, req.GPULayers, req.ContextSize, req.BatchSize, req.Host, req.FlashAttn, req.Jinja, strings.TrimSpace(req.DraftModel) != "", req.SpecType)
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = logF, logF
	if err := cmd.Start(); err != nil {
		logF.Close()
		errJSON(w, 500, "start failed: "+err.Error())
		return
	}
	logF.Close()

	os.WriteFile(serverPIDFile(), []byte(strconv.Itoa(cmd.Process.Pid)), 0644)
	gs := loadGasketState()
	gs.Model, gs.Config, gs.Port, gs.Router = model, req.Config, port, req.Router
	if req.Binary != "" {
		gs.Binary = req.Binary
	}
	saveGasketState(gs)

	wire(w, 200, map[string]any{"pid": cmd.Process.Pid, "port": port, "log": serverLogFile()})
}

func (h *Handler) serverStop(w http.ResponseWriter, r *http.Request) {
	st := serverStatus()
	if !st.Running {
		errJSON(w, 409, "not running")
		return
	}
	proc, err := os.FindProcess(st.PID)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	proc.Signal(os.Interrupt)
	time.Sleep(500 * time.Millisecond)
	os.Remove(serverPIDFile())
	wire(w, 200, map[string]string{"stopped": strconv.Itoa(st.PID)})
}

func (h *Handler) serverLog(w http.ResponseWriter, r *http.Request) {
	n := 100
	if v := r.URL.Query().Get("n"); v != "" {
		if i, err := strconv.Atoi(v); err == nil && i > 0 {
			n = i
		}
	}
	lines := tailLog(serverLogFile(), n)
	wire(w, 200, map[string]any{"lines": lines, "file": serverLogFile()})
}

// ── Chat ──────────────────────────────────────────────────────────────────────

func (h *Handler) chatStream(w http.ResponseWriter, r *http.Request) {
	var req ChatRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	if loadGasketState().Router && strings.TrimSpace(req.Model) == "" {
		errJSON(w, 400, "Choose a model before starting chat")
		return
	}
	if req.Model == "" {
		req.Model = "local"
	}
	port := strings.TrimSpace(req.Port)
	if port == "" {
		port = loadGasketState().Port
	}
	if port == "" {
		port = "8080"
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		errJSON(w, http.StatusBadRequest, "Enter a valid server port from 1 to 65535")
		return
	}
	streamChat(w, req.Messages, req.Model, port)
}

func (h *Handler) chatModels(w http.ResponseWriter, r *http.Request) {
	ids, err := fetchServerModels()
	if err != nil {
		wire(w, 200, map[string]any{"models": []string{}, "error": err.Error()})
		return
	}
	wire(w, 200, map[string]any{"models": ids})
}

// ── Build ─────────────────────────────────────────────────────────────────────

func (h *Handler) buildStart(w http.ResponseWriter, r *http.Request) {
	var cfg BuildConfig
	if json.NewDecoder(r.Body).Decode(&cfg) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	if cfg.SourceDir == "" {
		home, _ := os.UserHomeDir()
		cfg.SourceDir = filepath.Join(home, "ai_stack", "llama.cpp")
	}
	streamBuild(w, cfg)
}

func (h *Handler) buildStatusHandler(w http.ResponseWriter, r *http.Request) {
	wire(w, 200, buildStatus())
}

// ── Logs ──────────────────────────────────────────────────────────────────────

func (h *Handler) logTail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	logs := knownLogs()
	path, ok := logs[name]
	if !ok {
		errJSON(w, 404, "unknown log: "+name)
		return
	}
	n := 200
	if v := r.URL.Query().Get("n"); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			n = i
		}
	}
	lines := tailLog(path, n)
	wire(w, 200, map[string]any{"lines": lines, "file": path})
}

func (h *Handler) logStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	logs := knownLogs()
	path, ok := logs[name]
	if !ok {
		http.Error(w, "unknown log", 404)
		return
	}
	streamLog(w, r, path)
}

func (h *Handler) logClear(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	logs := knownLogs()
	path, ok := logs[name]
	if !ok {
		errJSON(w, 404, "unknown log")
		return
	}
	os.WriteFile(path, []byte{}, 0644)
	wire(w, 200, map[string]string{"cleared": path})
}

// ── Downloads ─────────────────────────────────────────────────────────────────

func (h *Handler) downloadStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string `json:"url"`
		DestDir string `json:"dest_dir"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		errJSON(w, 400, "bad JSON")
		return
	}
	job, err := startDownload(req.URL, req.DestDir)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	wire(w, 200, job)
}

func (h *Handler) downloadStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dlMu.RLock()
	job := dlJobs[id]
	dlMu.RUnlock()
	if job == nil {
		errJSON(w, 404, "job not found")
		return
	}
	wire(w, 200, job)
}

func (h *Handler) downloadStream(w http.ResponseWriter, r *http.Request) {
	sseDownloadProgress(w, r, r.PathValue("id"))
}

func (h *Handler) listDownloads(w http.ResponseWriter, r *http.Request) {
	dlMu.RLock()
	defer dlMu.RUnlock()
	jobs := make([]*DownloadJob, 0, len(dlJobs))
	for _, j := range dlJobs {
		jobs = append(jobs, j)
	}
	wire(w, 200, jobs)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
