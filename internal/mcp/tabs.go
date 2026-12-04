package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/api"
	"github.com/imyousuf/agentic-test-runner/internal/ops"
)

// browserTabs answers browser_tabs: this server's own browser (if started)
// plus the extension tabs the browser daemon knows. The extension connects to
// the daemon, not to this stdio server, so those are fetched from it.
func (s *Server) browserTabs(ctx context.Context, args map[string]any) (string, error) {
	var req ops.TabsRequest
	if err := ops.MapToStruct(args, &req); err != nil {
		return "", err
	}
	var ext []ops.ExtensionTab
	note := ""
	if req.Source != "rod" {
		tabs, daemonNote, err := daemonExtensionTabs(ctx)
		if err != nil {
			note = "extension tabs unavailable: " + err.Error()
		} else {
			note = daemonNote
		}
		ext = tabs
	}
	res, err := ops.Tabs(ctx, s.browser, ext, req)
	if err != nil {
		return "", err
	}
	out := map[string]any{"tabs": res.Tabs, "count": res.Count}
	if note != "" {
		out["note"] = note
	}
	data, err := json.MarshalIndent(out, "", "  ")
	return string(data), err
}

// daemonExtensionTabs returns the daemon's extension tabs and its note on
// them (why they are missing or empty).
func daemonExtensionTabs(ctx context.Context) ([]ops.ExtensionTab, string, error) {
	state, err := api.GetRunningState()
	if err != nil {
		return nil, "", err
	}
	if state == nil {
		return nil, "", fmt.Errorf("no browser daemon is running (atr browser start)")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, state.Endpoint+"/api/v1/tabs?source=extension", nil)
	if err != nil {
		return nil, "", err
	}
	if t := api.TokenFor(state.Endpoint); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("asking the daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("the daemon answered %s; is it an older build without the extension?", resp.Status)
	}
	var body struct {
		Success bool           `json:"success"`
		Error   string         `json:"error"`
		Data    ops.TabsResult `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, "", fmt.Errorf("reading the daemon's answer: %w", err)
	}
	if !body.Success {
		return nil, "", fmt.Errorf("%s", body.Error)
	}
	var out []ops.ExtensionTab
	for _, t := range body.Data.Tabs {
		out = append(out, ops.ExtensionTab{Profile: t.Profile, TabID: t.TabID, URL: t.URL, Title: t.Title, Active: t.Active, Shared: t.Shared, Watcher: t.Watcher})
	}
	return out, body.Data.Note, nil
}
