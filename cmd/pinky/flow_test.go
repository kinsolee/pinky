package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DIYgod/pinky/internal/flow"
)

func TestFlowHelpAndUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}, {"tiktok-shop-links", "-h"}, {"tiktok-shop-links", "--help"}} {
		if code := exitCode(dispatch("flow", args)); code != 0 {
			t.Errorf("flow %q: exit %d, want 0", args, code)
		}
	}
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"--fake"},
		{"tiktok-shop-links"},
		{"tiktok-shop-links", "--keyword", "fone", "--count", "0"},
		{"tiktok-shop-links", "--keyword", "fone", "--count", "11"},
		{"tiktok-shop-links", "--keyword", "fone", "--launch", "bad"},
		{"tiktok-shop-links", "--keyword", "fone", "stray"},
	} {
		if code := exitCode(dispatch("flow", args)); code != 2 {
			t.Errorf("flow %q: exit %d, want 2", args, code)
		}
	}
}

func TestFlowCLIFakeAndJSONErrors(t *testing.T) {
	bin := buildPinky(t)
	home := pinkyHome(t)

	// Missing FLOW_JEV_API_KEY with --json returns valid JSON error and non-zero exit.
	cmd := exec.Command(bin, "flow", "tiktok-shop-links", "--fake", "--serial", "fake-pixel-9", "--keyword", "fone", "--json")
	cmd.Env = append(env(home), "FLOW_JEV_API_KEY=")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit when FLOW_JEV_API_KEY is missing")
	}
	var errOut flow.RunOutput
	if jErr := json.Unmarshal(stdout.Bytes(), &errOut); jErr != nil {
		t.Fatalf("expected JSON on stdout, got %q (%v)", stdout.String(), jErr)
	}
	if errOut.Success || errOut.Status != flow.StatusError || !strings.Contains(errOut.Reason, "FLOW_JEV_API_KEY") {
		t.Fatalf("unexpected JSON error output: %+v", errOut)
	}

	// Mock JEV server returns no_results so demo.World() fake-pixel-9 completes cleanly with --launch never.
	secretKey := "jev-cli-secret-12345"
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ans := map[string]any{
			"page":                map[string]any{"type": "choice", "choice": "no_results", "confidence": 0.98, "probabilities": map[string]float64{"no_results": 0.98}},
			"popup":               map[string]any{"type": "noul", "noul": 0.01},
			"share_open":          map[string]any{"type": "noul", "noul": 0.01},
			"no_results":          map[string]any{"type": "noul", "noul": 0.98},
			"popup_close":         map[string]any{"type": "box", "box": map[string]float64{"top": 0.1, "bottom": 0.14, "left": 0.85, "right": 0.9}, "confidence": 0.05},
			"loading":             map[string]any{"type": "noul", "noul": 0.01},
			"home_feed":           map[string]any{"type": "noul", "noul": 0.01},
			"shop_tab_present":    map[string]any{"type": "noul", "noul": 0.01},
			"shop_tab":            map[string]any{"type": "box", "box": map[string]float64{"top": 0.03, "bottom": 0.07, "left": 0.35, "right": 0.48}, "confidence": 0.05},
			"shop_search_present": map[string]any{"type": "noul", "noul": 0.01},
			"shop_search":         map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.8}, "confidence": 0.05},
			"consent_dialog":      map[string]any{"type": "noul", "noul": 0.01},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
	}))
	defer jevSrv.Close()

	// Unknown serial returns non-zero + JSON error.
	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(bin, "flow", "tiktok-shop-links", "--fake", "--serial", "does-not-exist", "--keyword", "fone", "--json")
	cmd.Env = append(env(home), "FLOW_JEV_BASE_URL="+jevSrv.URL, "FLOW_JEV_API_KEY="+secretKey)
	if err := cmd.Run(); err == nil {
		t.Fatalf("expected non-zero exit for missing serial")
	}
	cmd.Stdout = nil

	// Run with --fake --serial fake-pixel-9 --launch never --json: demo.Device starts on launcher
	// without TikTok installed, so RunTikTokShopLinks writes report.json and emits valid RunOutput JSON.
	runDir := filepath.Join(t.TempDir(), "flow-run")
	cmd = exec.Command(bin, "flow", "tiktok-shop-links", "--fake", "--serial", "fake-pixel-9", "--keyword", "fone", "--launch", "never", "--settle-ms", "1", "--run-dir", runDir, "--json")
	cmd.Env = append(env(home), "FLOW_JEV_BASE_URL="+jevSrv.URL, "FLOW_JEV_API_KEY="+secretKey)
	stdout.Reset()
	stderr.Reset()
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	_ = cmd.Run()
	var out flow.RunOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid RunOutput JSON on stdout: %v\n%s", err, stdout.String())
	}
	if out.Serial != "fake-pixel-9" || out.Playbook != "tiktok-shop-links" {
		t.Fatalf("unexpected RunOutput: %+v", out)
	}
	if strings.Contains(stdout.String(), secretKey) || strings.Contains(stderr.String(), secretKey) {
		t.Fatalf("API key leaked in CLI output")
	}
	if _, err := os.Stat(filepath.Join(runDir, "report.json")); err != nil {
		t.Fatalf("expected report.json in runDir: %v", err)
	}
}
