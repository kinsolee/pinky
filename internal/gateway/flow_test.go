package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/driver/fake"
	"github.com/DIYgod/pinky/internal/flow"
	"github.com/DIYgod/pinky/internal/policy"
	"github.com/DIYgod/pinky/internal/screen"
)

func newFakeFlowGateway(t *testing.T) (*Gateway, *fake.Device) {
	t.Helper()
	dev := fake.NewDevice("pixel", "Pixel 9")
	pol := policy.Default()
	g, err := New(Options{
		Providers:       []driver.Provider{fake.NewProvider(dev)},
		Policy:          pol,
		TrustNewAgents:  true,
		DataDir:         t.TempDir(),
		ApprovalTimeout: 3 * time.Second,
		MaxBlock:        2 * time.Second,
		SettleMax:       200 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
		DiscoverEvery:   20 * time.Millisecond,
		NoScreenshots:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g, dev
}

func startMockTikTokJevServer(t *testing.T, dev *fake.Device, copiedLink string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	stage := "search"
	setScr := func(s string) {
		var el []screen.Element
		switch s {
		case "search":
			el = []screen.Element{
				{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}},
			}
		case "search_typed":
			el = []screen.Element{
				{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}},
			}
		case "detail":
			el = []screen.Element{
				{Ref: 1, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 900, Y: 120, W: 90, H: 90}},
			}
		case "share":
			el = []screen.Element{
				{Ref: 1, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 100, Y: 1850, W: 180, H: 140}},
			}
		}
		dev.SetScreen(&screen.Screen{
			Width: 1080, Height: 2400, Orientation: "portrait",
			App:      screen.App{ID: flow.TikTokPackage, Name: "TikTok"},
			Elements: el,
		})
	}
	setScr(stage)
	dev.OnInput(func(a fake.Action) {
		var setClip string
		mu.Lock()
		switch stage {
		case "search":
			if a.Kind == "type" && a.Text == "fone" {
				stage = "search_typed"
			}
		case "search_typed":
			if a.Kind == "key" && a.Text == "enter" {
				stage = "grid"
			}
		case "grid":
			if a.Kind == "tap" {
				stage = "detail"
			}
		case "detail":
			if a.Kind == "tap" {
				stage = "share"
			}
		case "share":
			if a.Kind == "tap" {
				setClip = copiedLink
				stage = "detail"
			} else if a.Kind == "key" && a.Text == "back" {
				stage = "grid"
			}
		}
		next := stage
		mu.Unlock()
		if setClip != "" {
			_ = dev.SetClipboard(context.Background(), setClip)
		}
		setScr(next)
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		st := stage
		mu.Unlock()

		ans := make(map[string]any)
		if _, isCrop := req.Questions["risky"]; isCrop {
			ans["risky"] = map[string]any{"type": "noul", "noul": 0.02}
		} else {
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					switch st {
					case "search", "search_typed":
						ch = "search_input"
					case "detail", "share":
						ch = "product_detail"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "field_has_keyword":
					v := 0.01
					if st == "search_typed" || st == "grid" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "share_open":
					v := 0.01
					if st == "share" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "share_icon_present":
					v := 0.01
					if st == "detail" {
						v = 0.95
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "share_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.83, "right": 0.92}, "confidence": 0.92}
				case "copy_link_present":
					v := 0.01
					if st == "share" {
						v = 0.95
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "copy_link":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.77, "bottom": 0.83, "left": 0.09, "right": 0.26}, "confidence": 0.92}
				case "top_left_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "top_left_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.05, "right": 0.45}, "confidence": 0.92}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunFlowEndToEndAndRedaction(t *testing.T) {
	ctx := context.Background()
	g, dev := newFakeFlowGateway(t)
	longURL := "https://shop.tiktok.com/view/product/1729482716253647599?user_id=u_secret_123&sec_user_id=sec_secret_456&og_info=og_secret_789"
	jevSrv := startMockTikTokJevServer(t, dev, longURL)

	secretKey := "jev-secret-key-998877"
	t.Setenv("FLOW_JEV_BASE_URL", jevSrv.URL)
	t.Setenv("FLOW_JEV_API_KEY", secretKey)

	s, _ := connect(t, g, "Collect TikTok product links")
	runDir := t.TempDir()
	res := s.RunFlow(ctx, FlowRequest{
		Flow:         "tiktok-shop-links",
		Keyword:      "fone",
		Count:        1,
		MaxSteps:     20,
		TimeBudgetMS: 30000,
		SettleMS:     1,
		Launch:       "restart",
		RunDir:       runDir,
	})
	mustStatus(t, res, StatusSettled)
	if res.Flow == nil || !res.Flow.Success || res.Flow.Status != flow.StatusDone {
		t.Fatalf("unexpected flow result: %+v (msg=%q)", res.Flow, res.Message)
	}
	if len(res.Flow.Items) != 1 {
		t.Fatalf("expected 1 item, got %+v", res.Flow.Items)
	}
	item := res.Flow.Items[0]
	if item.ProductID != "1729482716253647599" {
		t.Fatalf("unexpected productId: %+v", item)
	}
	if item.Link != "https://shop.tiktok.com/view/product/1729482716253647599" {
		t.Fatalf("expected query-stripped link, got %q", item.Link)
	}
	if _, err := os.Stat(filepath.Join(runDir, item.ProductScreenshot.File)); err != nil {
		t.Fatalf("expected product screenshot in runDir: %v", err)
	}

	rawRes, _ := json.Marshal(res)
	for _, sensitive := range []string{secretKey, "user_id", "sec_user_id", "og_info", "u_secret_123", "sec_secret_456", "og_secret_789"} {
		if strings.Contains(string(rawRes), sensitive) {
			t.Fatalf("result leaked %q: %s", sensitive, rawRes)
		}
	}

	tasks, err := g.History(ctx, HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range tasks[0].Steps {
		for _, sensitive := range []string{secretKey, "user_id", "sec_user_id", "og_info", "u_secret_123"} {
			if strings.Contains(st.Text, sensitive) || strings.Contains(st.Args, sensitive) {
				t.Fatalf("history step leaked %q: %+v", sensitive, st)
			}
		}
	}
}

func TestRunFlowValidationAndSecurity(t *testing.T) {
	ctx := context.Background()
	g, _ := newFakeFlowGateway(t)

	// Calling without an active phone_connect lease is rejected.
	unconnected := g.OpenSession(agent)
	t.Cleanup(unconnected.Close)
	if res := unconnected.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone"}); res.Error != ErrInvalidArgument {
		t.Fatalf("unconnected session should fail with invalid_argument, got %+v", res)
	}

	s, _ := connect(t, g, "Flow security test")

	// Unknown flow returns invalid_argument.
	if res := s.RunFlow(ctx, FlowRequest{Flow: "unknown-flow", Keyword: "fone"}); res.Error != ErrInvalidArgument {
		t.Fatalf("unknown flow should return invalid_argument, got %+v", res)
	}
	// Missing keyword returns invalid_argument.
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "  "}); res.Error != ErrInvalidArgument {
		t.Fatalf("empty keyword should return invalid_argument, got %+v", res)
	}
	// Bad count returns invalid_argument.
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone", Count: 11}); res.Error != ErrInvalidArgument {
		t.Fatalf("count=11 should return invalid_argument, got %+v", res)
	}

	// ScopeReadOnly is rejected with scope_denied.
	g.SetAgentScope(agent.Name, Scope{Mode: ScopeReadOnly})
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone"}); res.Error != ErrScopeDenied {
		t.Fatalf("ScopeReadOnly should return scope_denied, got %+v", res)
	}

	// ScopeWatchOnly is rejected with scope_denied.
	g.SetAgentScope(agent.Name, Scope{Mode: ScopeWatchOnly})
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone"}); res.Error != ErrScopeDenied {
		t.Fatalf("ScopeWatchOnly should return scope_denied, got %+v", res)
	}

	// Restore ScopeEverything, verify RuleReadOnly returns blocked_by_policy.
	g.SetAgentScope(agent.Name, Scope{Mode: ScopeEverything})
	if err := g.SetReadOnly("pixel", true); err != nil {
		t.Fatal(err)
	}
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone"}); res.Status != StatusBlocked || res.Rule != policy.RuleReadOnly {
		t.Fatalf("RuleReadOnly should return blocked_by_policy, got %+v", res)
	}
	if err := g.SetReadOnly("pixel", false); err != nil {
		t.Fatal(err)
	}

	// Blocking com.zhiliaoapp.musically returns blocked_by_policy.
	if err := g.SetAppBlocked(screen.App{ID: flow.TikTokPackage, Name: "TikTok"}, true); err != nil {
		t.Fatal(err)
	}
	if res := s.RunFlow(ctx, FlowRequest{Flow: "tiktok-shop-links", Keyword: "fone"}); res.Status != StatusBlocked {
		t.Fatalf("blocked %s should return blocked_by_policy, got %+v", flow.TikTokPackage, res)
	}
}
