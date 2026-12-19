package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func routerURL(path string) string {
	port := loadGasketState().Port
	if port == "" {
		port = "8080"
	}
	return fmt.Sprintf("http://127.0.0.1:%s%s", port, path)
}

func proxyRouterRequest(w http.ResponseWriter, r *http.Request, method, path string, body any) {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			errJSON(w, http.StatusBadRequest, "invalid request")
			return
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(r.Context(), method, routerURL(path), payload)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		errJSON(w, http.StatusBadGateway, "Cannot reach the llama.cpp router. Check that it is running and supports router mode.")
		return
	}
	defer resp.Body.Close()
	response, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		errJSON(w, http.StatusBadGateway, "Could not read router response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(response)
}

func (h *Handler) routerModels(w http.ResponseWriter, r *http.Request) {
	path := "/models"
	if r.URL.Query().Get("reload") == "1" {
		path += "?reload=1"
	}
	proxyRouterRequest(w, r, http.MethodGet, path, nil)
}

func (h *Handler) routerLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil || strings.TrimSpace(req.Model) == "" {
		errJSON(w, http.StatusBadRequest, "Choose a model to load")
		return
	}
	proxyRouterRequest(w, r, http.MethodPost, "/models/load", req)
}

func (h *Handler) routerUnload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil || strings.TrimSpace(req.Model) == "" {
		errJSON(w, http.StatusBadRequest, "Choose a model to unload")
		return
	}
	proxyRouterRequest(w, r, http.MethodPost, "/models/unload", req)
}
