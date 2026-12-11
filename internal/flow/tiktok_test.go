package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/driver/fake"
	"github.com/DIYgod/pinky/internal/screen"
)

// countingDevice wraps *fake.Device to track Observe/Screenshot/AppManager calls and verify no double Observe.
type countingDevice struct {
	*fake.Device
	observeCalls atomic.Int32
	stopCalls    atomic.Int32
}

func (c *countingDevice) Observe(ctx context.Context, opt driver.ObserveOptions) (*screen.Screen, error) {
	if opt.OCR {
		panic("unexpected Observe with OCR: true")
	}
	c.observeCalls.Add(1)
	return c.Device.Observe(ctx, opt)
}

func (c *countingDevice) InspectPackage(context.Context, []string) (driver.Package, error) {
	return driver.Package{}, nil
}
func (c *countingDevice) InstallPackage(context.Context, []string) error { return nil }
func (c *countingDevice) UninstallApp(context.Context, string) error     { return nil }
func (c *countingDevice) StopApp(_ context.Context, _ string) error {
	c.stopCalls.Add(1)
	return nil
}

func TestImageEncodingAndAnchorFrame(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1080, 2400))
	for y := 0; y < 2400; y++ {
		for x := 0; x < 1080; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 120, G: 150, B: 180, A: 255})
		}
	}

	enc, err := EncodeJevScreen(src, DefaultJevScreenMaxEdge)
	if err != nil {
		t.Fatalf("EncodeJevScreen failed: %v", err)
	}
	if enc.SourceWidth != 1080 || enc.SourceHeight != 2400 {
		t.Fatalf("source size = %dx%d, want 1080x2400", enc.SourceWidth, enc.SourceHeight)
	}
	if enc.Image.Format != "jpg" || enc.Image.Width != 576 || enc.Image.Height != 1280 {
		t.Fatalf("encoded JEV image = %s %dx%d, want jpg 576x1280", enc.Image.Format, enc.Image.Width, enc.Image.Height)
	}
	if len(enc.Image.Data) == 0 {
		t.Fatal("empty JPEG output")
	}

	// Product screenshot lossless PNG + 0600 + sha256.
	dir := t.TempDir()
	shot, err := SaveProductScreenshot(dir, 1, 5, src)
	if err != nil {
		t.Fatalf("SaveProductScreenshot failed: %v", err)
	}
	if shot.File != "item-1-product.png" || shot.Width != 1080 || shot.Height != 2400 || shot.Step != 5 {
		t.Fatalf("unexpected shot metadata: %+v", shot)
	}
	fullPath := filepath.Join(dir, shot.File)
	info, err := os.Stat(fullPath)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != shot.SHA256 {
		t.Fatalf("sha256 mismatch")
	}
	decoded, err := png.Decode(strings.NewReader(string(raw)))
	if err != nil || decoded.Bounds().Dx() != 1080 || decoded.Bounds().Dy() != 2400 {
		t.Fatalf("decoded PNG invalid: err=%v", err)
	}

	// Black screen detection.
	black := image.NewRGBA(image.Rect(0, 0, 400, 800))
	if !IsBlackImage(black) {
		t.Fatal("expected black image to be detected")
	}
	if IsBlackImage(src) {
		t.Fatal("expected non-black image not to be detected as black")
	}
}

func TestDetectConsentTerms(t *testing.T) {
	strong := &screen.Screen{
		Width: 1080, Height: 2400,
		Elements: []screen.Element{
			{Role: screen.RoleText, Label: "By continuing to use TikTok you agree to these terms", Bounds: screen.Rect{X: 100, Y: 800, W: 800, H: 100}},
		},
	}
	det := DetectConsentInTree(strong)
	if !det.Present || det.Source != "tree" {
		t.Fatalf("expected strong consent detection, got %+v", det)
	}

	weakWithAck := &screen.Screen{
		Width: 1080, Height: 2400,
		Elements: []screen.Element{
			{Role: screen.RoleText, Label: "Virtual Items and Rewards Policy update", Bounds: screen.Rect{X: 100, Y: 800, W: 800, H: 100}},
			{Role: screen.RoleButton, Label: "Got it", Bounds: screen.Rect{X: 400, Y: 1200, W: 280, H: 90}},
		},
	}
	det2 := DetectConsentInTree(weakWithAck)
	if !det2.Present || det2.Term != "policy" {
		t.Fatalf("expected weak+ack consent detection, got %+v", det2)
	}

	weakWithoutAck := &screen.Screen{
		Width: 1080, Height: 2400,
		Elements: []screen.Element{
			{Role: screen.RoleText, Label: "Return policy", Bounds: screen.Rect{X: 100, Y: 800, W: 300, H: 50}},
		},
	}
	if d := DetectConsentInTree(weakWithoutAck); d.Present {
		t.Fatalf("ordinary return policy without ack should not trigger consent: %+v", d)
	}
}

func TestTikTokShopLinksEndToEndItems(t *testing.T) {
	type simState string
	const (
		stFeed       simState = "feed"
		stShop       simState = "shop"
		stSearch     simState = "search_empty"
		stSearchText simState = "search_typed"
		stGrid       simState = "grid"
		stProduct1   simState = "product_1"
		stShare1     simState = "share_1"
		stProduct2   simState = "product_2"
		stShare2     simState = "share_2"
	)

	var mu sync.Mutex
	curState := stFeed
	itemIdx := 0

	fakeDev := fake.NewDevice("SER-001", "Pixel")
	dev := &countingDevice{Device: fakeDev}

	screenFor := func(s simState) *screen.Screen {
		base := &screen.Screen{
			Width:       1080,
			Height:      2400,
			Orientation: "portrait",
			App:         screen.App{ID: TikTokPackage, Name: "TikTok"},
		}
		switch s {
		case stFeed:
			base.Elements = []screen.Element{
				{Ref: 1, Role: screen.RoleTab, Label: "Shop", Bounds: screen.Rect{X: 380, Y: 80, W: 140, H: 90}},
			}
		case stShop:
			base.Elements = []screen.Element{
				{Ref: 2, Role: screen.RoleButton, Label: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 800, H: 100}},
			}
		case stSearch:
			base.Keyboard = true
			base.Elements = []screen.Element{
				{Ref: 3, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}},
			}
		case stSearchText:
			base.Keyboard = true
			base.Elements = []screen.Element{
				{Ref: 3, Role: screen.RoleInput, Label: "fone bluetooth", Content: "fone bluetooth", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}},
			}
		case stGrid:
			base.Elements = []screen.Element{
				{Ref: 4, Role: screen.RoleText, Label: "Best match", Bounds: screen.Rect{X: 40, Y: 280, W: 220, H: 60}},
			}
		case stProduct1, stProduct2:
			base.Elements = []screen.Element{
				{Ref: 5, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}},
			}
		case stShare1, stShare2:
			base.Elements = []screen.Element{
				{Ref: 6, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}},
			}
		}
		return base
	}

	fakeDev.SetScreen(screenFor(stFeed))
	fakeDev.OnInput(func(a fake.Action) {
		if a.Kind == "set_clipboard" {
			return
		}
		var setClip string
		mu.Lock()
		switch curState {
		case stFeed:
			if a.Kind == "tap" {
				curState = stShop
			}
		case stShop:
			if a.Kind == "tap" {
				curState = stSearch
			}
		case stSearch:
			if a.Kind == "type" && a.Text == "fone bluetooth" {
				curState = stSearchText
			}
		case stSearchText:
			if a.Kind == "key" && a.Text == "enter" {
				curState = stGrid
			}
		case stGrid:
			if a.Kind == "tap" {
				itemIdx++
				if itemIdx == 1 {
					curState = stProduct1
				} else {
					curState = stProduct2
				}
			}
		case stProduct1:
			if a.Kind == "tap" {
				curState = stShare1
			} else if a.Kind == "key" && a.Text == "back" {
				curState = stGrid
			}
		case stShare1:
			if a.Kind == "tap" {
				setClip = "https://vt.tiktok.com/ZSMitem1/"
				curState = stProduct1
			}
		case stProduct2:
			if a.Kind == "tap" {
				curState = stShare2
			} else if a.Kind == "key" && a.Text == "back" {
				curState = stGrid
			}
		case stShare2:
			if a.Kind == "tap" {
				setClip = "https://vt.tiktok.com/ZSMitem2/"
				curState = stProduct2
			}
		}
		nextScr := screenFor(curState)
		mu.Unlock()
		if setClip != "" {
			_ = fakeDev.SetClipboard(context.Background(), setClip)
		}
		fakeDev.SetScreen(nextScr)
	})

	// Mock JEV server responding based on current simulated screen.
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(body, &req)

		mu.Lock()
		st := curState
		mu.Unlock()

		ans := make(map[string]any)
		addDefaultBase := func(page string, shareOpen bool) {
			ans["page"] = map[string]any{"type": "choice", "choice": page, "confidence": 0.96, "probabilities": map[string]float64{page: 0.96}}
			ans["popup"] = map[string]any{"type": "noul", "noul": 0.02}
			so := 0.01
			if shareOpen {
				so = 0.97
			}
			ans["share_open"] = map[string]any{"type": "noul", "noul": so}
			ans["no_results"] = map[string]any{"type": "noul", "noul": 0.01}
			ans["popup_close"] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.1, "bottom": 0.14, "left": 0.85, "right": 0.9}, "confidence": 0.05}
			ans["loading"] = map[string]any{"type": "noul", "noul": 0.01}
			hf := 0.02
			if page == "video_feed" {
				hf = 0.95
			}
			ans["home_feed"] = map[string]any{"type": "noul", "noul": hf}
			ans["consent_dialog"] = map[string]any{"type": "noul", "noul": 0.01}
		}

		if _, isCrop := req.Questions["risky"]; isCrop {
			ans["risky"] = map[string]any{"type": "noul", "noul": 0.03}
			if _, hasConfirm := req.Questions["confirm"]; hasConfirm {
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			}
		} else {
			var pageName string
			var shareOpen bool
			switch st {
			case stFeed:
				pageName = "video_feed"
			case stShop:
				pageName = "shop_home"
			case stSearch, stSearchText:
				pageName = "search_input"
			case stGrid:
				pageName = "results_grid"
			case stProduct1, stProduct2:
				pageName = "product_detail"
			case stShare1, stShare2:
				pageName = "product_detail"
				shareOpen = true
			}
			addDefaultBase(pageName, shareOpen)

			for qName, qSpec := range req.Questions {
				if _, already := ans[qName]; already {
					continue
				}
				switch qName {
				case "shop_tab_present":
					v := 0.05
					if st == stFeed {
						v = 0.95
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "shop_tab":
					conf := 0.1
					if st == stFeed {
						conf = 0.9
					}
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.03, "bottom": 0.07, "left": 0.35, "right": 0.48}, "confidence": conf}
				case "shop_search_present":
					v := 0.02
					if st == stShop {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "shop_search":
					conf := 0.05
					if st == stShop {
						conf = 0.93
					}
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.85}, "confidence": conf}
				case "field_has_keyword":
					v := 0.02
					if st == stSearchText || st == stGrid {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "search_button_present":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "search_button":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.8, "right": 0.95}, "confidence": 0.91}
				case "top_left_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
				case "top_left_sold":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.91}
				case "top_left_live", "top_left_ad":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.02}
				case "top_left_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.88}
				case "top_right_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.94}
				case "top_right_sold", "top_right_live":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.02}
				case "top_right_ad":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.90}
				case "top_right_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.05}
				case "share_icon_present":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "share_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
				case "copy_link_present":
					cp := 0.02
					if shareOpen {
						cp = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": cp}
				case "copy_link":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.9}
				case "relevant":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
				case "product_sheet":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.03}
				case "sheet_share_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.3, "bottom": 0.34, "left": 0.7, "right": 0.75}, "confidence": 0.1}
				case "sheet_cart_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.3, "bottom": 0.34, "left": 0.81, "right": 0.86}, "confidence": 0.1}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
		}

		respBytes, _ := json.Marshal(map[string]any{
			"model":   "jev-preview",
			"answers": ans,
			"usage":   map[string]int{"input_tokens": 50, "output_tokens": 10},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	defer jevSrv.Close()

	jevClient, err := NewJevClient(JevConfig{
		Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"},
		Model:   "jev-preview",
	})
	if err != nil {
		t.Fatalf("NewJevClient: %v", err)
	}

	linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://vt.tiktok.com/ZSMitem1/":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647581?user_id=u1"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case "https://vt.tiktok.com/ZSMitem2/":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://shop.tiktok.com/view/product/1729482716253647582?sec_user_id=s2&og_info=og2"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	runDir := filepath.Join(t.TempDir(), "run-items")
	out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
		Serial: "SER-001",
		Device: dev,
		Jev:    jevClient,
		LinkResolver: &LinkResolver{
			Transport: linkRT,
			Backoff:   []time.Duration{time.Millisecond},
		},
		RunDir: runDir,
		Sleep:  func(context.Context, time.Duration) error { return nil },
	}, TiktokShopLinksParams{
		Keyword:    "fone bluetooth",
		Count:      2,
		MaxScrolls: 4,
	})
	if err != nil {
		t.Fatalf("RunTikTokShopLinks failed: %v", err)
	}
	if !out.Success || out.Status != StatusDone {
		t.Fatalf("unexpected run status: status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
	}
	if dev.stopCalls.Load() != 1 {
		t.Fatalf("StopApp calls = %d, want 1 for LaunchRestart", dev.stopCalls.Load())
	}
	// Verify no double Observe: one Observe per step!
	if int(dev.observeCalls.Load()) != out.Steps {
		t.Fatalf("Observe calls (%d) != steps (%d): possible double observe", dev.observeCalls.Load(), out.Steps)
	}

	res, ok := out.Result.(*TiktokShopLinksResult)
	if !ok {
		t.Fatalf("unexpected Result type: %T", out.Result)
	}
	if res.NoResults || len(res.Items) != 2 || len(res.Links) != 2 || len(res.ProductIDs) != 2 {
		t.Fatalf("unexpected result counts: %+v", res)
	}
	if res.Items[0].ProductID != "1729482716253647581" || res.Items[0].FinalURL != "https://www.tiktok.com/view/product/1729482716253647581" {
		t.Fatalf("unexpected item 0: %+v", res.Items[0])
	}
	if res.Items[1].ProductID != "1729482716253647582" || res.Items[1].FinalURL != "https://www.tiktok.com/view/product/1729482716253647582" || !res.Items[1].Ad {
		t.Fatalf("unexpected item 1: %+v", res.Items[1])
	}
	if res.Items[0].ProductScreenshot.Step < 1 || res.Items[1].ProductScreenshot.Step < 1 {
		t.Fatalf("invalid screenshot step index: %+v / %+v", res.Items[0].ProductScreenshot, res.Items[1].ProductScreenshot)
	}
	if out.CoordSources.Tree == 0 || out.CoordSources.JevBox == 0 || out.CoordSources.JevBoxMirrored == 0 {
		t.Fatalf("expected tree, jev_box, and jev_box_mirrored coordSources, got %+v", out.CoordSources)
	}

	// Verify report.json on disk matches RunOutput schema with no null slices.
	reportRaw, err := os.ReadFile(filepath.Join(runDir, "report.json"))
	if err != nil {
		t.Fatalf("read report.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(reportRaw, &parsed); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if parsed["version"] != float64(1) || parsed["status"] != "done" || parsed["success"] != true {
		t.Fatalf("unexpected report.json header: %v", parsed)
	}
	resJSON := parsed["result"].(map[string]any)
	for _, sliceKey := range []string{"links", "productIds", "items", "duplicates", "unresolved"} {
		if _, isArr := resJSON[sliceKey].([]any); !isArr {
			t.Fatalf("result.%s is not a JSON array: %T", sliceKey, resJSON[sliceKey])
		}
	}
}

func TestTikTokShopLinksNoResults(t *testing.T) {
	var mu sync.Mutex
	stage := "search_empty"

	fakeDev := fake.NewDevice("SER-002", "Pixel")
	setSearchScreen := func(content string) {
		fakeDev.SetScreen(&screen.Screen{
			Width: 1080, Height: 2400, Orientation: "portrait", Keyboard: true,
			App: screen.App{ID: TikTokPackage, Name: "TikTok"},
			Elements: []screen.Element{
				{Ref: 1, Role: screen.RoleInput, Label: content, Content: content, Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}},
			},
		})
	}
	setSearchScreen("")
	fakeDev.OnInput(func(a fake.Action) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case a.Kind == "type" && a.Text == "nonexistent xyz":
			stage = "search_typed"
			setSearchScreen("nonexistent xyz")
		case a.Kind == "key" && a.Text == "enter" && stage == "search_typed":
			stage = "no_results"
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App: screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: []screen.Element{
					{Ref: 2, Role: screen.RoleText, Label: "No results found", Bounds: screen.Rect{X: 200, Y: 900, W: 680, H: 80}},
				},
			})
		}
	})

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		for qName, qSpec := range req.Questions {
			switch qName {
			case "page":
				choice := "search_input"
				if st == "no_results" {
					choice = "no_results"
				}
				ans[qName] = map[string]any{"type": "choice", "choice": choice, "confidence": 0.97, "probabilities": map[string]float64{choice: 0.97}}
			case "no_results":
				v := 0.01
				if st == "no_results" {
					v = 0.98
				}
				ans[qName] = map[string]any{"type": "noul", "noul": v}
			case "field_has_keyword":
				v := 0.01
				if st == "search_typed" {
					v = 0.96
				}
				ans[qName] = map[string]any{"type": "noul", "noul": v}
			default:
				if qSpec.Type == "box" {
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.8}, "confidence": 0.1}
				} else {
					ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
	}))
	defer jevSrv.Close()

	jevClient, err := NewJevClient(JevConfig{
		Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"},
	})
	if err != nil {
		t.Fatalf("NewJevClient: %v", err)
	}

	runDir := filepath.Join(t.TempDir(), "run-no-results")
	out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
		Serial:     "SER-002",
		Device:     fakeDev,
		Jev:        jevClient,
		LaunchMode: LaunchIfNeeded,
		RunDir:     runDir,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}, DefaultTiktokShopLinksParams("nonexistent xyz"))
	if err != nil {
		t.Fatalf("RunTikTokShopLinks failed: %v", err)
	}
	if !out.Success || out.Status != StatusDone {
		t.Fatalf("expected done/success, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
	}
	res := out.Result.(*TiktokShopLinksResult)
	if !res.NoResults || len(res.Items) != 0 || res.SearchEpochs != 1 {
		t.Fatalf("unexpected noResults payload: %+v", res)
	}
}

func TestTikTokConsentDialogNeedsHuman(t *testing.T) {
	fakeDev := fake.NewDevice("SER-003", "Pixel")
	fakeDev.SetScreen(&screen.Screen{
		Width: 1080, Height: 2400, Orientation: "portrait",
		App: screen.App{ID: TikTokPackage, Name: "TikTok"},
		Elements: []screen.Element{
			{Ref: 1, Role: screen.RoleText, Label: "We updated our Terms of Service. By continuing to use TikTok you agree.", Bounds: screen.Rect{X: 100, Y: 900, W: 880, H: 150}},
			{Ref: 2, Role: screen.RoleButton, Label: "Got it", Bounds: screen.Rect{X: 400, Y: 1300, W: 280, H: 90}},
		},
	})

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"model": "jev-preview",
			"answers": map[string]any{
				"page":                map[string]any{"type": "choice", "choice": "other", "confidence": 0.9, "probabilities": map[string]float64{"other": 0.9}},
				"popup":               map[string]any{"type": "noul", "noul": 0.9},
				"share_open":          map[string]any{"type": "noul", "noul": 0.01},
				"no_results":          map[string]any{"type": "noul", "noul": 0.01},
				"popup_close":         map[string]any{"type": "box", "box": map[string]float64{"top": 0.1, "bottom": 0.14, "left": 0.85, "right": 0.9}, "confidence": 0.1},
				"loading":             map[string]any{"type": "noul", "noul": 0.01},
				"home_feed":           map[string]any{"type": "noul", "noul": 0.01},
				"shop_tab_present":    map[string]any{"type": "noul", "noul": 0.01},
				"shop_tab":            map[string]any{"type": "box", "box": map[string]float64{"top": 0.03, "bottom": 0.07, "left": 0.35, "right": 0.48}, "confidence": 0.01},
				"shop_search_present": map[string]any{"type": "noul", "noul": 0.01},
				"shop_search":         map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.8}, "confidence": 0.01},
				"consent_dialog":      map[string]any{"type": "noul", "noul": 0.95},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer jevSrv.Close()

	jevClient, err := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
	if err != nil {
		t.Fatalf("NewJevClient: %v", err)
	}

	out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
		Serial:     "SER-003",
		Device:     fakeDev,
		Jev:        jevClient,
		LaunchMode: LaunchNever,
		RunDir:     t.TempDir(),
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}, DefaultTiktokShopLinksParams("fone"))
	if err != nil {
		t.Fatalf("RunTikTokShopLinks error: %v", err)
	}
	if out.Success || out.Status != StatusFailed || !strings.HasPrefix(out.Reason, ConsentNeedsHuman) {
		t.Fatalf("expected consent_dialog_needs_human failure, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
	}
	if out.Consent == nil || !out.Consent.Present {
		t.Fatalf("expected ConsentStop metadata, got %+v", out.Consent)
	}
	for _, act := range fakeDev.Actions() {
		if act.Kind == "tap" {
			t.Fatalf("expected zero taps on consent screen, got tap %+v", act)
		}
	}
}

func TestTikTokPopupLiveRoomSheetAndMaxScrolls(t *testing.T) {
	t.Run("popup_close_and_live_room_exit", func(t *testing.T) {
		var mu sync.Mutex
		stage := "popup"
		fakeDev := fake.NewDevice("SER-004", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "popup":
				el = []screen.Element{
					{Ref: 1, Role: screen.RoleButton, Label: "Close", Bounds: screen.Rect{X: 900, Y: 250, W: 70, H: 70}},
				}
			case "live":
				el = []screen.Element{
					{Ref: 2, Role: screen.RoleText, Label: "LIVE host", Bounds: screen.Rect{X: 50, Y: 100, W: 300, H: 60}},
				}
			case "no_results":
				el = []screen.Element{
					{Ref: 3, Role: screen.RoleText, Label: "No results found", Bounds: screen.Rect{X: 200, Y: 900, W: 600, H: 80}},
				}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			mu.Lock()
			if stage == "popup" && a.Kind == "tap" {
				stage = "live"
			} else if stage == "live" && a.Kind == "key" && a.Text == "back" {
				stage = "no_results"
			}
			next := stage
			mu.Unlock()
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					if st == "live" {
						ch = "live_room"
					} else if st == "no_results" {
						ch = "no_results"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "popup":
					v := 0.01
					if st == "popup" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "popup_close":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.10, "bottom": 0.14, "left": 0.83, "right": 0.90}, "confidence": 0.92}
				case "no_results":
					v := 0.01
					if st == "no_results" {
						v = 0.97
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.2, "bottom": 0.5, "left": 0.1, "right": 0.4}, "confidence": 0.1}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:     "SER-004",
			Device:     fakeDev,
			Jev:        jevClient,
			LaunchMode: LaunchNever,
			RunDir:     t.TempDir(),
			Sleep:      func(context.Context, time.Duration) error { return nil },
		}, DefaultTiktokShopLinksParams("fone"))
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success {
			t.Fatalf("expected success, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if res.LiveRoomEntries != 1 || !res.NoResults {
			t.Fatalf("expected LiveRoomEntries=1 and NoResults=true, got %+v", res)
		}
	})

	t.Run("sheet_share_derived_and_max_scrolls", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		fakeDev := fake.NewDevice("SER-005", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			if s == "search" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			} else if s == "search_typed" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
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
					stage = "sheet"
				}
			case "sheet":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMsheet1/"
					stage = "sheet"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			}
			if stage == "sheet" && a.Kind == "key" && a.Text == "back" {
				stage = "grid"
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.94}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "sheet" || st == "share" {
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
					case "product_sheet":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "sheet_share_icon":
						// Low confidence so sheetShareCandidates derives share from sheet_cart_icon - 0.11!
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.70, "right": 0.74}, "confidence": 0.05}
					case "sheet_cart_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.80, "right": 0.86}, "confidence": 0.90}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.95
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.75, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.05, "right": 0.45}, "confidence": 0.90}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647599"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		// Ask for 2 items with only 1 card and MaxScrolls: 0 -> collects 1 item then hits maxScrolls!
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-005",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 2, MaxScrolls: 0})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if out.Success || out.Status != StatusFailed || !strings.Contains(out.Reason, "0 scrolls") {
			for _, st := range out.StepLog {
				t.Logf("step %d goal=%s decision=%q actions=%v", st.Index, st.Goal, st.Decision, st.Actions)
			}
			t.Fatalf("expected maxScrolls failure, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if out.CoordSources.Derived == 0 {
			t.Fatalf("expected derived coordSource from sheet cart offset, got %+v", out.CoordSources)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || !res.Items[0].Sheet {
			t.Fatalf("expected 1 sheet item in partial result, got %+v", res.Items)
		}
	})
}

func TestTikTokUncertainRecoveryTransientSettleAndBack(t *testing.T) {
	t.Run("settle_wait_on_product_detail", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		uncertainRemaining := 0
		var sleepCalls int

		fakeDev := fake.NewDevice("SER-U01", "Pixel")
		dev := &countingDevice{Device: fakeDev}
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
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
					stage = "uncertain_product"
					uncertainRemaining = 2
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMsettle1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						switch st {
						case "uncertain_product":
							ans[qName] = map[string]any{"type": "choice", "choice": "product_detail", "confidence": 0.40, "probabilities": map[string]float64{"product_detail": 0.40}}
						case "search", "search_typed":
							ans[qName] = map[string]any{"type": "choice", "choice": "search_input", "confidence": 0.96, "probabilities": map[string]float64{"search_input": 0.96}}
						case "grid":
							ans[qName] = map[string]any{"type": "choice", "choice": "results_grid", "confidence": 0.96, "probabilities": map[string]float64{"results_grid": 0.96}}
						case "product", "share":
							ans[qName] = map[string]any{"type": "choice", "choice": "product_detail", "confidence": 0.96, "probabilities": map[string]float64{"product_detail": 0.96}}
						}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647601"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-U01",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep: func(_ context.Context, d time.Duration) error {
				mu.Lock()
				sleepCalls++
				if stage == "uncertain_product" && d >= DefaultColdStartDelay {
					uncertainRemaining--
					if uncertainRemaining == 0 {
						stage = "product"
						setScr("product")
					}
				}
				mu.Unlock()
				return nil
			},
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got status=%s reason=%q", out.Status, out.Reason)
		}
		if dev.stopCalls.Load() != 0 {
			t.Fatalf("expected 0 restarts on transient settle recovery, got %d", dev.stopCalls.Load())
		}
		for _, act := range fakeDev.Actions() {
			if act.Kind == "key" && act.Text == "back" {
				t.Fatalf("expected 0 BACK keys during settle recovery, got %+v", act)
			}
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].ProductID != "1729482716253647601" {
			t.Fatalf("unexpected items: %+v", res.Items)
		}
		if sleepCalls < 2 {
			t.Fatalf("expected at least 2 sleep calls, got %d", sleepCalls)
		}
	})

	t.Run("back_from_other_to_results_grid_and_reset_counters", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		fakeDev := fake.NewDevice("SER-U02", "Pixel")
		dev := &countingDevice{Device: fakeDev}
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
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
					// First tap hits top_left -> lands on "other"; second tap hits top_right -> lands on "product".
					if a.P.X < 540 {
						stage = "stuck_other"
					} else {
						stage = "product"
					}
				}
			case "stuck_other":
				if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMback1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						switch st {
						case "search", "search_typed":
							ch = "search_input"
						case "stuck_other":
							ch = "other"
						case "product", "share":
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.95, "probabilities": map[string]float64{ch: 0.95}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price", "top_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647602"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-U02",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got status=%s reason=%q", out.Status, out.Reason)
		}
		if dev.stopCalls.Load() != 0 {
			t.Fatalf("expected 0 restarts when BACK recovered to grid, got %d", dev.stopCalls.Load())
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].Position != CardTopRight || res.Items[0].ProductID != "1729482716253647602" {
			t.Fatalf("expected item from top_right after BACK recovery, got %+v", res.Items)
		}
	})
}

func TestTikTokUncertainRecoveryDirtyStartupAndMidRunRestart(t *testing.T) {
	t.Run("dirty_uncertain_at_startup_recovers_via_restart", func(t *testing.T) {
		var mu sync.Mutex
		stage := "dirty_uncertain"
		splashWaits := 0

		fakeDev := fake.NewDevice("SER-U03", "Pixel")
		dev := &countingDevice{Device: fakeDev}
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "feed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleTab, Label: "Shop", Bounds: screen.Rect{X: 380, Y: 80, W: 140, H: 90}}}
			case "shop":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 800, H: 100}}}
			case "search":
				el = []screen.Element{{Ref: 3, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 3, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 4, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 5, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "dirty_uncertain":
				if a.Kind == "launch" {
					// Simulate one post-restart uncertain splash frame before settling to feed.
					stage = "post_restart_splash"
					splashWaits = 1
				}
			case "feed":
				if a.Kind == "tap" {
					stage = "shop"
				}
			case "shop":
				if a.Kind == "tap" {
					stage = "search"
				}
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
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMdirty1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						switch st {
						case "dirty_uncertain", "post_restart_splash":
							ans[qName] = map[string]any{"type": "choice", "choice": "other", "confidence": 0.30, "probabilities": map[string]float64{"other": 0.30}}
						case "feed":
							ans[qName] = map[string]any{"type": "choice", "choice": "video_feed", "confidence": 0.96, "probabilities": map[string]float64{"video_feed": 0.96}}
						case "shop":
							ans[qName] = map[string]any{"type": "choice", "choice": "shop_home", "confidence": 0.96, "probabilities": map[string]float64{"shop_home": 0.96}}
						case "search", "search_typed":
							ans[qName] = map[string]any{"type": "choice", "choice": "search_input", "confidence": 0.96, "probabilities": map[string]float64{"search_input": 0.96}}
						case "grid":
							ans[qName] = map[string]any{"type": "choice", "choice": "results_grid", "confidence": 0.96, "probabilities": map[string]float64{"results_grid": 0.96}}
						case "product", "share":
							ans[qName] = map[string]any{"type": "choice", "choice": "product_detail", "confidence": 0.96, "probabilities": map[string]float64{"product_detail": 0.96}}
						}
					case "home_feed":
						v := 0.01
						if st == "feed" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_tab_present":
						v := 0.01
						if st == "feed" {
							v = 0.95
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_tab":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.03, "bottom": 0.07, "left": 0.35, "right": 0.48}, "confidence": 0.90}
					case "shop_search_present":
						v := 0.01
						if st == "shop" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_search":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.85}, "confidence": 0.93}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647603"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-U03",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep: func(_ context.Context, _ time.Duration) error {
				mu.Lock()
				if stage == "post_restart_splash" {
					splashWaits--
					if splashWaits <= 0 {
						stage = "feed"
						setScr("feed")
					}
				}
				mu.Unlock()
				return nil
			},
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got status=%s reason=%q", out.Status, out.Reason)
		}
		if dev.stopCalls.Load() != 1 {
			t.Fatalf("expected 1 RestartApp stop call, got %d", dev.stopCalls.Load())
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].ProductID != "1729482716253647603" {
			t.Fatalf("unexpected items: %+v", res.Items)
		}
		// Ensure zero taps occurred while on uncertain steps.
		for _, st := range out.StepLog {
			if st.Index <= 5 {
				for _, act := range st.Actions {
					if act["type"] == "tap" {
						t.Fatalf("unexpected tap during uncertain recovery at step %d: %+v", st.Index, act)
					}
				}
			}
		}
	})

	t.Run("mid_run_restart_preserves_items_and_relocates_cleanly", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		epoch := 1
		splashWaits := 0

		fakeDev := fake.NewDevice("SER-U04", "Pixel")
		dev := &countingDevice{Device: fakeDev}
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "feed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleTab, Label: "Shop", Bounds: screen.Rect{X: 380, Y: 80, W: 140, H: 90}}}
			case "shop":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 800, H: 100}}}
			case "search":
				el = []screen.Element{{Ref: 3, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 3, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product1", "product2":
				el = []screen.Element{{Ref: 4, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share1", "share2":
				el = []screen.Element{{Ref: 5, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "feed":
				if a.Kind == "tap" {
					stage = "shop"
				}
			case "shop":
				if a.Kind == "tap" {
					stage = "search"
				}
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
					if epoch == 1 && a.P.X < 540 {
						stage = "product1"
					} else if epoch == 1 && a.P.X >= 540 {
						// Second card in epoch 1 lands on persistently uncertain screen.
						stage = "mid_uncertain"
					} else {
						stage = "product2"
					}
				}
			case "mid_uncertain":
				if a.Kind == "launch" {
					epoch = 2
					stage = "post_restart_splash"
					splashWaits = 1
				}
			case "product1":
				if a.Kind == "tap" {
					stage = "share1"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share1":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMkeep1/"
					stage = "product1"
				}
			case "product2":
				if a.Kind == "tap" {
					stage = "share2"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share2":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMkeep2/"
					stage = "product2"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						switch st {
						case "mid_uncertain", "post_restart_splash":
							ans[qName] = map[string]any{"type": "choice", "choice": "other", "confidence": 0.40, "probabilities": map[string]float64{"other": 0.40}}
						case "feed":
							ans[qName] = map[string]any{"type": "choice", "choice": "video_feed", "confidence": 0.96, "probabilities": map[string]float64{"video_feed": 0.96}}
						case "shop":
							ans[qName] = map[string]any{"type": "choice", "choice": "shop_home", "confidence": 0.96, "probabilities": map[string]float64{"shop_home": 0.96}}
						case "search", "search_typed":
							ans[qName] = map[string]any{"type": "choice", "choice": "search_input", "confidence": 0.96, "probabilities": map[string]float64{"search_input": 0.96}}
						case "grid":
							ans[qName] = map[string]any{"type": "choice", "choice": "results_grid", "confidence": 0.96, "probabilities": map[string]float64{"results_grid": 0.96}}
						case "product1", "share1", "product2", "share2":
							ans[qName] = map[string]any{"type": "choice", "choice": "product_detail", "confidence": 0.96, "probabilities": map[string]float64{"product_detail": 0.96}}
						}
					case "home_feed":
						v := 0.01
						if st == "feed" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_tab_present":
						v := 0.01
						if st == "feed" {
							v = 0.95
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_tab":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.03, "bottom": 0.07, "left": 0.35, "right": 0.48}, "confidence": 0.90}
					case "shop_search_present":
						v := 0.01
						if st == "shop" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "shop_search":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.09, "left": 0.1, "right": 0.85}, "confidence": 0.93}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open":
						v := 0.01
						if st == "share1" || st == "share2" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link_present":
						v := 0.01
						if st == "share1" || st == "share2" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price", "top_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case "https://vt.tiktok.com/ZSMkeep1/":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647611"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647612"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-U04",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep: func(_ context.Context, _ time.Duration) error {
				mu.Lock()
				if stage == "post_restart_splash" {
					splashWaits--
					if splashWaits <= 0 {
						stage = "feed"
						setScr("feed")
					}
				}
				mu.Unlock()
				return nil
			},
		}, TiktokShopLinksParams{Keyword: "fone", Count: 2, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got status=%s reason=%q", out.Status, out.Reason)
		}
		if dev.stopCalls.Load() != 1 {
			t.Fatalf("expected 1 RestartApp stop call, got %d", dev.stopCalls.Load())
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 2 || res.Items[0].ProductID != "1729482716253647611" || res.Items[1].ProductID != "1729482716253647612" {
			t.Fatalf("expected both pre-restart and post-restart items preserved, got %+v", res.Items)
		}
	})

	t.Run("dirty_share_and_product_at_startup_unwinds_cleanly", func(t *testing.T) {
		var mu sync.Mutex
		stage := "share"
		fakeDev := fake.NewDevice("SER-U05", "Pixel")
		dev := &countingDevice{Device: fakeDev}
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product", "dirty_product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		inStartup := true
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "share":
				if inStartup && a.Kind == "key" && a.Text == "back" {
					stage = "dirty_product"
				} else if !inStartup && a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMunwind1/"
					stage = "product"
				}
			case "dirty_product":
				if a.Kind == "key" && a.Text == "back" {
					stage = "dirty_grid"
				}
			case "dirty_grid":
				if a.Kind == "key" && a.Text == "back" {
					stage = "search"
					inStartup = false
				}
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
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						mu.Lock()
						startup := inStartup
						mu.Unlock()
						ch := "results_grid"
						switch st {
						case "share":
							if startup {
								// Share panel obscuring background -> page uncertain while share_open=true.
								ans[qName] = map[string]any{"type": "choice", "choice": "product_detail", "confidence": 0.40, "probabilities": map[string]float64{"product_detail": 0.40}}
								continue
							}
							ch = "product_detail"
						case "dirty_product", "product":
							ch = "product_detail"
						case "search", "search_typed":
							ch = "search_input"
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
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.96}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647615"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-U05",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got status=%s reason=%q", out.Status, out.Reason)
		}
		if dev.stopCalls.Load() != 0 {
			t.Fatalf("expected 0 restarts unwinding share/product/grid at startup, got %d", dev.stopCalls.Load())
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].ProductID != "1729482716253647615" {
			t.Fatalf("unexpected items: %+v", res.Items)
		}
	})
}

func TestTikTokUncertainRecoveryPersistentFailsClosed(t *testing.T) {
	fakeDev := fake.NewDevice("SER-U06", "Pixel")
	dev := &countingDevice{Device: fakeDev}
	fakeDev.SetScreen(&screen.Screen{
		Width: 1080, Height: 2400, Orientation: "portrait",
		App: screen.App{ID: TikTokPackage, Name: "TikTok"},
	})

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		ans := make(map[string]any)
		for qName, qSpec := range req.Questions {
			if qName == "page" {
				ans[qName] = map[string]any{"type": "choice", "choice": "other", "confidence": 0.40, "probabilities": map[string]float64{"other": 0.40}}
			} else if qSpec.Type == "box" {
				ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
			} else {
				ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
	}))
	defer jevSrv.Close()

	jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
	out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
		Serial:     "SER-U06",
		Device:     dev,
		Jev:        jevClient,
		LaunchMode: LaunchNever,
		RunDir:     t.TempDir(),
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 2})
	if err != nil {
		t.Fatalf("RunTikTokShopLinks: %v", err)
	}
	if out.Success || out.Status != StatusFailed {
		t.Fatalf("expected failed status on persistent uncertain, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
	}
	if !strings.Contains(out.Reason, "takeovers are disabled") {
		t.Fatalf("expected takeover-disabled fail-closed reason, got %q", out.Reason)
	}
	if dev.stopCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 bounded RestartApp stop calls, got %d", dev.stopCalls.Load())
	}
	if out.Steps >= DefaultMaxSteps {
		t.Fatalf("expected bounded failure well below MaxSteps (%d), got %d steps", DefaultMaxSteps, out.Steps)
	}
	for _, act := range fakeDev.Actions() {
		if act.Kind == "tap" {
			t.Fatalf("expected zero taps on persistent uncertain screen, got %+v", act)
		}
	}
}

func TestTikTokPickNoOpGuardAndSkipUnlocated(t *testing.T) {
	t.Run("skips_unlocated_cards_for_located_card", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		fakeDev := fake.NewDevice("SER-P01", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 1, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" && a.Text == "tapete" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMpick1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price", "top_right_price", "bottom_left_price", "bottom_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						// Partially scrolled off top (center Y=0.185 < 0.20 and conf 0.53 < 0.60).
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.11, "bottom": 0.26, "left": 0.02, "right": 0.47}, "confidence": 0.53}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.15, "bottom": 0.27, "left": 0.50, "right": 0.97}, "confidence": 0.22}
					case "bottom_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.68, "bottom": 0.91, "left": 0.01, "right": 0.46}, "confidence": 0.78}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647701"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P01",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 1, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].Position != CardBottomLeft {
			t.Fatalf("expected immediate pick of bottom_left card, got %+v", res.Items)
		}
		// Step 1-2: reach_search/type -> results/pick, then product -> share, no empty open_share step!
		for _, st := range out.StepLog {
			if st.Goal == string(goalOpenShare) && len(st.Actions) == 0 {
				t.Fatalf("unexpected empty open_share no-op step %d: %+v", st.Index, st)
			}
		}
		if out.Steps != 5 {
			t.Fatalf("expected 5 steps (search->type->results/pick->product->share), got %d", out.Steps)
		}
	})

	t.Run("all_cards_unlocated_stays_in_pick", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		fakeDev := fake.NewDevice("SER-P02", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			if s == "search" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			} else if s == "search_typed" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			mu.Lock()
			if stage == "search" && a.Kind == "type" && a.Text == "tapete" {
				stage = "search_typed"
			} else if stage == "search_typed" && a.Kind == "key" && a.Text == "enter" {
				stage = "grid"
			}
			next := stage
			mu.Unlock()
			setScr(next)
		})
		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					if st == "search" || st == "search_typed" {
						ch = "search_input"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "field_has_keyword":
					v := 0.01
					if st == "search_typed" || st == "grid" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "top_left_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "top_left_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.10}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:     "SER-P02",
			Device:     fakeDev,
			Jev:        jevClient,
			LaunchMode: LaunchNever,
			RunDir:     t.TempDir(),
			Sleep:      func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if out.Success || !strings.Contains(out.Reason, "takeovers are disabled") {
			t.Fatalf("expected takeover-disabled failure after 2 misses, got status=%s reason=%q", out.Status, out.Reason)
		}
		if out.Steps != 5 {
			t.Fatalf("expected 5 steps (search, type, results+scroll, pick, pick; no open_share transition), got %d", out.Steps)
		}
		for _, st := range out.StepLog {
			if st.Goal == string(goalOpenShare) {
				t.Fatalf("must not transition to open_share when no card was tapped: step %d", st.Index)
			}
		}
	})

	t.Run("remaining_unlocated_scrolls_when_opened_nonempty", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		fakeDev := fake.NewDevice("SER-P03", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product1", "product2":
				el = []screen.Element{{Ref: 1, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share1", "share2":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" && a.Text == "tapete" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid1"
				}
			case "grid1":
				if a.Kind == "tap" {
					stage = "product1"
				} else if a.Kind == "swipe" {
					stage = "grid2"
				}
			case "product1":
				if a.Kind == "tap" {
					stage = "share1"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid1"
				}
			case "share1":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMscr1/"
					stage = "product1"
				}
			case "grid2":
				if a.Kind == "tap" {
					stage = "product2"
				}
			case "product2":
				if a.Kind == "tap" {
					stage = "share2"
				}
			case "share2":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMscr2/"
					stage = "product2"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product1" || st == "share1" || st == "product2" || st == "share2" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid1" || st == "grid2" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "bottom_left_price":
						v := 0.95
						if st == "grid2" {
							v = 0.02
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_card":
						if st == "grid1" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.11, "bottom": 0.25, "left": 0.02, "right": 0.47}, "confidence": 0.40}
						} else {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
						}
					case "bottom_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.65, "bottom": 0.92, "left": 0.02, "right": 0.48}, "confidence": 0.85}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share1" || st == "share2" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			id := "1729482716253647711"
			if strings.Contains(r.URL.String(), "ZSMscr2") {
				id = "1729482716253647712"
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/" + id}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P03",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 2, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done after scrolling past unlocated top_left, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 2 {
			t.Fatalf("expected 2 items, got %+v", res.Items)
		}
	})
}

func TestTikTokShareTapRetryAndCardSettle(t *testing.T) {
	runScenario := func(t *testing.T, swallowsBeforeOpen int, slowOpenWaits int) {
		t.Helper()
		var mu sync.Mutex
		stage := "search"
		shareTapAttempts := 0
		waitAfterShare := 0
		var sleepLog []time.Duration

		fakeDev := fake.NewDevice("SER-SH", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 1, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" && a.Text == "tapete" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					shareTapAttempts++
					if shareTapAttempts > swallowsBeforeOpen {
						if slowOpenWaits > 0 {
							stage = "share_opening"
							waitAfterShare = slowOpenWaits
						} else {
							stage = "share"
						}
					}
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMretry1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" || st == "share_opening" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647721"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-SH",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep: func(_ context.Context, d time.Duration) error {
				mu.Lock()
				sleepLog = append(sleepLog, d)
				if stage == "share_opening" && d == 800*time.Millisecond {
					waitAfterShare--
					if waitAfterShare <= 0 {
						stage = "share"
						setScr("share")
					}
				}
				mu.Unlock()
				return nil
			},
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected done, got %s: %s", out.Status, out.Reason)
		}
		if out.Fallbacks != 0 {
			t.Fatalf("expected 0 takeover/miss fallbacks, got %d", out.Fallbacks)
		}
		// Verify card tap sleep is >= 1750ms, Share tap sleep is DefaultShareSettleDelay (1700ms), Copy link tap sleep is 150ms, and gallery swipe settle is 350ms.
		if len(sleepLog) < 6 {
			t.Fatalf("expected at least 6 sleep calls, got %v", sleepLog)
		}
		if sleepLog[2] < 1750*time.Millisecond {
			t.Fatalf("card tap settle = %v, want >= 1750ms", sleepLog[2])
		}
		if sleepLog[3] != DefaultShareSettleDelay {
			t.Fatalf("Share tap settle = %v, want %v", sleepLog[3], DefaultShareSettleDelay)
		}
		if sleepLog[len(sleepLog)-2] != DefaultClipboardPollInterval {
			t.Fatalf("Copy link tap settle = %v, want %v", sleepLog[len(sleepLog)-2], DefaultClipboardPollInterval)
		}
		if sleepLog[len(sleepLog)-1] != 350*time.Millisecond {
			t.Fatalf("gallery swipe settle = %v, want 350ms", sleepLog[len(sleepLog)-1])
		}
	}

	t.Run("skeleton_pdp_swallows_first_share_tap_second_tap_succeeds", func(t *testing.T) {
		runScenario(t, 1, 0)
	})

	t.Run("slow_share_sheet_renders_during_share_waits_without_miss", func(t *testing.T) {
		runScenario(t, 0, 2)
	})

	t.Run("third_share_tap_succeeds_before_miss", func(t *testing.T) {
		runScenario(t, 2, 1)
	})
}

func TestTikTokAsyncShortLinkResolution(t *testing.T) {
	var mu sync.Mutex
	stage := "search"
	itemNum := 0
	item1ResolveStarted := make(chan struct{})
	gridAfterBackObserved := make(chan struct{})
	var gridAfterBackSignalled atomic.Bool
	var resolveCalls atomic.Int32

	fakeDev := fake.NewDevice("SER-ASY", "Pixel")
	setScr := func(s string) {
		el := []screen.Element{}
		switch s {
		case "search":
			el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
		case "search_typed":
			el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
		case "product":
			el = []screen.Element{{Ref: 1, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
		case "share":
			el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
		}
		fakeDev.SetScreen(&screen.Screen{
			Width: 1080, Height: 2400, Orientation: "portrait",
			App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
			Elements: el,
		})
	}
	setScr(stage)
	fakeDev.OnInput(func(a fake.Action) {
		if a.Kind == "set_clipboard" {
			return
		}
		var setClip string
		mu.Lock()
		switch stage {
		case "search":
			if a.Kind == "type" && a.Text == "tapete" {
				stage = "search_typed"
			}
		case "search_typed":
			if a.Kind == "key" && a.Text == "enter" {
				stage = "grid"
			}
		case "grid":
			if a.Kind == "tap" {
				itemNum++
				stage = "product"
			}
		case "product":
			if a.Kind == "tap" {
				stage = "share"
			} else if a.Kind == "key" && a.Text == "back" {
				stage = "grid"
			}
		case "share":
			if a.Kind == "tap" {
				switch itemNum {
				case 1:
					setClip = "https://vt.tiktok.com/ZSMasync1/"
				case 2:
					// Duplicate of item 1 product ID to verify dedup after async item 1!
					setClip = "https://vt.tiktok.com/ZSMasyncDup/"
				default:
					setClip = "https://vt.tiktok.com/ZSMasync2/"
				}
				stage = "product"
			}
		}
		next := stage
		mu.Unlock()
		if setClip != "" {
			_ = fakeDev.SetClipboard(context.Background(), setClip)
		}
		setScr(next)
	})

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		st := stage
		n := itemNum
		mu.Unlock()

		// Signal once the next Observe() after BACK from item 1 has started!
		if st == "grid" && n == 1 && !gridAfterBackSignalled.Swap(true) {
			close(gridAfterBackObserved)
		}

		ans := make(map[string]any)
		if _, isCrop := req.Questions["risky"]; isCrop {
			ans["risky"] = map[string]any{"type": "noul", "noul": 0.02}
			ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
		} else {
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					if st == "search" || st == "search_typed" {
						ch = "search_input"
					} else if st == "product" || st == "share" {
						ch = "product_detail"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "field_has_keyword":
					v := 0.01
					if st == "search_typed" || st == "grid" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "top_left_price", "top_right_price", "bottom_left_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "top_left_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
				case "top_right_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
				case "bottom_left_card":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.62, "bottom": 0.90, "left": 0.04, "right": 0.48}, "confidence": 0.90}
				case "share_open", "copy_link_present":
					v := 0.01
					if st == "share" {
						v = 0.97
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "share_icon_present":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "share_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
				case "copy_link":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
				case "relevant":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
	}))
	defer jevSrv.Close()

	linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resolveCalls.Add(1)
		u := r.URL.String()
		if strings.Contains(u, "ZSMasync1") {
			close(item1ResolveStarted)
			// Block item 1 resolution until BACK + next Observe() has ALREADY started (proving overlap!).
			select {
			case <-gridAfterBackObserved:
			case <-time.After(2 * time.Second):
				t.Error("item 1 link resolution did not overlap with BACK + next Observe()")
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647731"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		if strings.Contains(u, "ZSMasyncDup") {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647731"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647732"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})

	jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
	out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
		Serial:       "SER-ASY",
		Device:       fakeDev,
		Jev:          jevClient,
		LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
		LaunchMode:   LaunchNever,
		RunDir:       t.TempDir(),
		Sleep:        func(context.Context, time.Duration) error { return nil },
	}, TiktokShopLinksParams{Keyword: "tapete", Count: 2, MaxScrolls: 1})
	if err != nil {
		t.Fatalf("RunTikTokShopLinks: %v", err)
	}
	if !out.Success || out.Status != StatusDone {
		t.Fatalf("expected done, got %s: %s", out.Status, out.Reason)
	}
	select {
	case <-item1ResolveStarted:
	default:
		t.Fatal("expected item 1 resolve to run")
	}
	if resolveCalls.Load() != 3 {
		t.Fatalf("expected 3 resolve calls (item1 + dup + item2), got %d", resolveCalls.Load())
	}
	res := out.Result.(*TiktokShopLinksResult)
	if len(res.Items) != 2 || len(res.Duplicates) != 1 || res.Duplicates[0] != "1729482716253647731" {
		t.Fatalf("unexpected items/duplicates: items=%+v dups=%v", res.Items, res.Duplicates)
	}
	if res.Items[0].ProductID != "1729482716253647731" || res.Items[1].ProductID != "1729482716253647732" {
		t.Fatalf("unexpected productIds: %+v", res.Items)
	}
	if err := AssertItemsResolved(res.Items); err != nil {
		t.Fatalf("AssertItemsResolved: %v", err)
	}
	if err := AssertItemScreenshots(res.Items, out.RunDir); err != nil {
		t.Fatalf("AssertItemScreenshots: %v", err)
	}
}

func TestTikTokShortListScrollsWithoutNewItemEarlyDone(t *testing.T) {
	t.Run("two_item_list_exits_done_after_two_scrolls_without_new_items", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		activePos := ""
		swipes := 0

		fakeDev := fake.NewDevice("SER-SHORT", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					if a.P.X < 540 {
						activePos = "left"
					} else {
						activePos = "right"
					}
					stage = "product"
				} else if a.Kind == "swipe" {
					swipes++
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					if activePos == "left" {
						setClip = "https://vt.tiktok.com/ZSMshort1/"
					} else {
						setClip = "https://vt.tiktok.com/ZSMshort2/"
					}
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price", "top_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pid := "1729482716253647801"
			if strings.Contains(r.URL.String(), "ZSMshort2") {
				pid = "1729482716253647802"
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/" + pid}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-SHORT",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 5, MaxScrolls: 4})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected clean StatusDone early exit, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if out.Steps >= DefaultMaxSteps {
			t.Fatalf("expected early exit well below DefaultMaxSteps (%d), got %d steps", DefaultMaxSteps, out.Steps)
		}
		mu.Lock()
		gotSwipes := swipes
		mu.Unlock()
		if gotSwipes != 2 {
			t.Fatalf("expected 2 scrolls before early exit (well before MaxScrolls=4), got %d", gotSwipes)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 2 {
			t.Fatalf("expected 2 unique items, got %d: %+v", len(res.Items), res.Items)
		}
		if len(res.Duplicates) != 4 {
			t.Fatalf("expected 4 duplicates across 2 scroll retries, got %d: %v", len(res.Duplicates), res.Duplicates)
		}
		if err := AssertItemsResolved(res.Items); err != nil {
			t.Fatalf("AssertItemsResolved: %v", err)
		}
		if err := AssertItemScreenshots(res.Items, out.RunDir); err != nil {
			t.Fatalf("AssertItemScreenshots: %v", err)
		}
	})

	t.Run("empty_list_still_fails_after_max_scrolls", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"

		fakeDev := fake.NewDevice("SER-EMPTY", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			if s == "search" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			} else if s == "search_typed" {
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "vazio", Content: "vazio", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)
		fakeDev.OnInput(func(a fake.Action) {
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			}
			next := stage
			mu.Unlock()
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					if st == "search" || st == "search_typed" {
						ch = "search_input"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "field_has_keyword":
					v := 0.01
					if st == "search_typed" || st == "grid" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:     "SER-EMPTY",
			Device:     fakeDev,
			Jev:        jevClient,
			LaunchMode: LaunchNever,
			RunDir:     t.TempDir(),
			Sleep:      func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "vazio", Count: 5, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if out.Success || out.Status != StatusFailed || !strings.Contains(out.Reason, "no product cards found after 2 scrolls") {
			t.Fatalf("expected StatusFailed on empty list after 2 scrolls, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
	})

	t.Run("normal_paging_resets_counter_when_new_item_found_on_second_scroll", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		activePos := ""
		swipes := 0

		fakeDev := fake.NewDevice("SER-PAGE", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					if a.P.X < 540 {
						activePos = "left"
					} else {
						activePos = "right"
					}
					stage = "product"
				} else if a.Kind == "swipe" {
					swipes++
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					// Scroll 0: item1 + item2; Scroll 1: duplicate item1 + item2; Scroll 2: new item3!
					if swipes >= 2 && activePos == "left" {
						setClip = "https://vt.tiktok.com/ZSMpage3/"
					} else if activePos == "left" {
						setClip = "https://vt.tiktok.com/ZSMpage1/"
					} else {
						setClip = "https://vt.tiktok.com/ZSMpage2/"
					}
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price", "top_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pid := "1729482716253647901"
			if strings.Contains(r.URL.String(), "ZSMpage2") {
				pid = "1729482716253647902"
			} else if strings.Contains(r.URL.String(), "ZSMpage3") {
				pid = "1729482716253647903"
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/" + pid}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-PAGE",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 3, MaxScrolls: 4})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone after finding 3rd item on scroll 2, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 3 {
			t.Fatalf("expected 3 unique items, got %d", len(res.Items))
		}
	})
}

func TestTikTokP01SheetAndFullScreenTreeFallback(t *testing.T) {
	t.Run("cafbff59_half_sheet_without_activity", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		var visualChecks atomic.Int32
		var confirmChecks atomic.Int32

		fakeDev := fake.NewDevice("SER-P01-A", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "carregador", Content: "carregador", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "sheet":
				el = []screen.Element{
					{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 730, Y: 740, W: 80, H: 80}},
					{Ref: 3, Role: screen.RoleButton, Label: "Buy now", Bounds: screen.Rect{X: 600, Y: 2150, W: 420, H: 120}},
				}
			case "share":
				el = []screen.Element{{Ref: 4, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			// App has no Activity field (matches FlowRuntime.Observe behavior).
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" && a.Text == "carregador" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					stage = "sheet"
				}
			case "sheet":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMcafbff/"
					stage = "sheet"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				visualChecks.Add(1)
				ans["risky"] = map[string]any{"type": "noul", "noul": 0.02}
				if _, hasConfirm := req.Questions["confirm"]; hasConfirm {
					confirmChecks.Add(1)
					ans["confirm"] = map[string]any{"type": "noul", "noul": 0.96}
				}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "sheet" || st == "share" {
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
					case "product_sheet":
						// Exact cafbff59 telemetry: 0.77 (< 0.85 T.Popup) with Activity="".
						ans[qName] = map[string]any{"type": "noul", "noul": 0.77}
					case "sheet_share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.68, "right": 0.75}, "confidence": 0.84}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.12}
					case "share_icon":
						// Exact cafbff59 false abort signal if routed to full-screen path.
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.68, "right": 0.75}, "confidence": 0.73}
					case "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.75, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.05, "right": 0.45}, "confidence": 0.90}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647991"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P01-A",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "carregador", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || !res.Items[0].Sheet {
			t.Fatalf("expected 1 half-sheet item with Sheet=true, got %+v", res.Items)
		}
		if visualChecks.Load() == 0 || confirmChecks.Load() == 0 {
			t.Fatalf("expected visualRiskCheck + SheetShareConfirm to run, got visual=%d confirm=%d", visualChecks.Load(), confirmChecks.Load())
		}
	})

	t.Run("isSheet_via_obs_tree_share_band_and_fail_closed_when_low", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		treeShareOnly := true

		fakeDev := fake.NewDevice("SER-P01-TREE", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "carregador", Content: "carregador", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				// Share node sits inside X >= 0.55, Y in 0.15..0.70.
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 720, Y: 800, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMtreesheet/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]struct {
					Type string `json:"type"`
				} `json:"questions"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			st := stage
			useTreeOnly := treeShareOnly
			mu.Unlock()

			ans := make(map[string]any)
			if _, isCrop := req.Questions["risky"]; isCrop {
				ans["risky"] = map[string]any{"type": "noul", "noul": 0.02}
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "product_sheet":
						// 0.35 (>= 0.25) triggers sheet via obs.Tree Share; 0.10 stays fail-closed!
						v := 0.10
						if useTreeOnly {
							v = 0.35
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "sheet_share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.68, "right": 0.75}, "confidence": 0.10}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.10}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.30}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.75, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.05, "right": 0.45}, "confidence": 0.90}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647992"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})
		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})

		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P01-TREE",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "carregador", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone via treeHasSheetShare, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if !res.Items[0].Sheet {
			t.Fatalf("expected Sheet=true when product_sheet=0.35 and obs.Tree Share in band")
		}

		// Now verify fail-closed when product_sheet=0.10 (< 0.25): isSheet=false, full-screen obs.Tree fallback handles it with Sheet=false!
		mu.Lock()
		treeShareOnly = false
		stage = "search"
		mu.Unlock()
		setScr("search")
		_ = fakeDev.SetClipboard(context.Background(), "")
		out2, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P01-TREE",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "carregador", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks fail-closed case: %v", err)
		}
		if !out2.Success || out2.Status != StatusDone {
			t.Fatalf("expected StatusDone via full-screen obs.Tree Share fallback, got %s: %s", out2.Status, out2.Reason)
		}
		res2 := out2.Result.(*TiktokShopLinksResult)
		if res2.Items[0].Sheet {
			t.Fatalf("expected Sheet=false (fail-closed) when product_sheet=0.10, got %+v", res2.Items[0])
		}
	})

	t.Run("fullscreen_obs_tree_share_fallback_with_visual_check", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		var confirmCalls atomic.Int32
		var tappedPoints []screen.Point

		fakeDev := fake.NewDevice("SER-P01-B", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{
					{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}},
					{Ref: 3, Role: screen.RoleButton, Label: "Add to cart", Bounds: screen.Rect{X: 950, Y: 110, W: 90, H: 90}},
					{Ref: 4, Role: screen.RoleButton, Label: "Buy now", Bounds: screen.Rect{X: 600, Y: 2150, W: 420, H: 120}},
				}
			case "share":
				el = []screen.Element{{Ref: 5, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			if a.Kind == "tap" {
				tappedPoints = append(tappedPoints, a.P)
			}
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
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMtreefb/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				if _, hasConfirm := req.Questions["confirm"]; hasConfirm {
					confirmCalls.Add(1)
					ans["confirm"] = map[string]any{"type": "noul", "noul": 0.94}
				}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "product_sheet":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.04}
					case "share_icon_present":
						// Low present + low box -> unusable JEV share_icon, must trigger obs.Tree fallback with VisualCheck:"always" + SheetShareConfirm!
						ans[qName] = map[string]any{"type": "noul", "noul": 0.20}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.88, "right": 0.95}, "confidence": 0.40}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.75, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "top_left_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.05, "right": 0.45}, "confidence": 0.90}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647993"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P01-B",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone via full-screen obs.Tree fallback, got %s: %s", out.Status, out.Reason)
		}
		if confirmCalls.Load() == 0 {
			t.Fatalf("expected VisualCheck: always with SheetShareConfirm on full-screen obs.Tree Share fallback")
		}
		if out.CoordSources.Tree == 0 {
			t.Fatalf("expected CoordTree tap for Share fallback, got %+v", out.CoordSources)
		}
		// Ensure Share center (~885, 155) was tapped and never Add to cart (~995) or Buy now (~810, 2210).
		var hitShare bool
		for _, pt := range tappedPoints {
			if pt.X >= 840 && pt.X <= 930 && pt.Y >= 110 && pt.Y <= 200 {
				hitShare = true
			}
			if pt.X >= 950 || pt.Y >= 2100 {
				t.Fatalf("tapped forbidden Cart/Buy now coordinate: %+v", pt)
			}
		}
		if !hitShare {
			t.Fatalf("expected tap on Share bounds, got %+v", tappedPoints)
		}
	})
}

func TestTikTokP11TopFragmentBoundedScroll(t *testing.T) {
	runCase := func(t *testing.T, locateOnScroll int) (*RunOutput, int) {
		t.Helper()
		var mu sync.Mutex
		stage := "search"
		swipes := 0

		fakeDev := fake.NewDevice("SER-P11", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					stage = "product"
				} else if a.Kind == "swipe" {
					swipes++
				}
			case "product":
				if a.Kind == "tap" {
					stage = "share"
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = "https://vt.tiktok.com/ZSMfrag1/"
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]struct {
					Type string `json:"type"`
				} `json:"questions"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			st := stage
			curSwipes := swipes
			mu.Unlock()

			ans := make(map[string]any)
			for qName, qSpec := range req.Questions {
				switch qName {
				case "page":
					ch := "results_grid"
					if st == "search" || st == "search_typed" {
						ch = "search_input"
					} else if st == "product" || st == "share" {
						ch = "product_detail"
					}
					ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
				case "field_has_keyword":
					v := 0.01
					if st == "search_typed" || st == "grid" {
						v = 0.96
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "top_left_price":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "top_left_card":
					if locateOnScroll >= 0 && curSwipes >= locateOnScroll {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					} else {
						// Top-edge clipped fragment: confidence 0.46 (< 0.60) and outside region (Y=0.05..0.16, height=0.11 < 0.15).
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.05, "bottom": 0.16, "left": 0.04, "right": 0.48}, "confidence": 0.46}
					}
				case "share_open", "copy_link_present":
					v := 0.01
					if st == "share" {
						v = 0.97
					}
					ans[qName] = map[string]any{"type": "noul", "noul": v}
				case "share_icon_present":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
				case "share_icon":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
				case "copy_link":
					ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
				case "relevant":
					ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
				default:
					if qSpec.Type == "box" {
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
					} else {
						ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/1729482716253647994"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P11",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: 1, MaxScrolls: 4})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		mu.Lock()
		gotSwipes := swipes
		mu.Unlock()
		return out, gotSwipes
	}

	t.Run("recovers_after_bounded_scrolls_when_len_opened_is_0", func(t *testing.T) {
		out, gotSwipes := runCase(t, 2)
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone after 2 bounded scrolls, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if gotSwipes != 2 {
			t.Fatalf("expected 2 bounded scrolls before locating card, got %d", gotSwipes)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 {
			t.Fatalf("expected 1 collected item, got %d", len(res.Items))
		}
	})

	t.Run("stops_with_miss_after_scrollsWithoutLocate_reaches_2", func(t *testing.T) {
		out, gotSwipes := runCase(t, -1)
		if out.Success || out.Status != StatusFailed {
			t.Fatalf("expected StatusFailed after 2 unlocated scrolls, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if gotSwipes != 2 {
			t.Fatalf("expected bounded limit of 2 scrolls without locate (not MaxScrolls=4), got %d", gotSwipes)
		}
		if !strings.Contains(out.Reason, "box confidence 0.46 is below 0.60") {
			t.Fatalf("expected box confidence 0.46 miss reason, got %q", out.Reason)
		}
	})
}

type galleryTestDevice struct {
	*fake.Device
	mu          sync.Mutex
	shotFn      func() (image.Image, error)
	swipeErrFn  func(from, to screen.Point, dur time.Duration) error
	swipeEvents []fake.Action
}

func (g *galleryTestDevice) Screenshot(ctx context.Context) (image.Image, error) {
	g.mu.Lock()
	fn := g.shotFn
	g.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return g.Device.Screenshot(ctx)
}

func (g *galleryTestDevice) Swipe(ctx context.Context, from, to screen.Point, dur time.Duration) error {
	g.mu.Lock()
	g.swipeEvents = append(g.swipeEvents, fake.Action{Kind: "swipe", P: from, To: to})
	fn := g.swipeErrFn
	g.mu.Unlock()
	if fn != nil {
		if err := fn(from, to, dur); err != nil {
			return err
		}
	}
	return g.Device.Swipe(ctx, from, to, dur)
}

func makeGalleryScreenImage(galleryR, galleryG, galleryB, statusR uint8) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 1080, 2400))
	for y := 0; y < 2400; y++ {
		c := color.RGBA{R: 245, G: 245, B: 245, A: 255}
		if y < 120 {
			c = color.RGBA{R: statusR, G: 20, B: 20, A: 255}
		} else if y >= 360 && y <= 1500 {
			c = color.RGBA{R: galleryR, G: galleryG, B: galleryB, A: 255}
		}
		for x := 0; x < 1080; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestTikTokP13GalleryCarouselCapture(t *testing.T) {
	setupGalleryTest := func(t *testing.T, sheetMode bool, count int, dev *galleryTestDevice, stagePtr *string, mu *sync.Mutex) (*httptest.Server, *LinkResolver) {
		t.Helper()
		itemIdx := 0
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "fone", Content: "fone", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				if sheetMode {
					el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 730, Y: 740, W: 80, H: 80}}}
				} else {
					el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
				}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			dev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr("search")

		dev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch *stagePtr {
			case "search":
				if a.Kind == "type" {
					*stagePtr = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					*stagePtr = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					itemIdx++
					*stagePtr = "product"
				}
			case "product":
				if a.Kind == "tap" {
					*stagePtr = "share"
				} else if a.Kind == "key" && a.Text == "back" {
					*stagePtr = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					setClip = fmt.Sprintf("https://vt.tiktok.com/ZSMgal%d/", itemIdx)
					*stagePtr = "product"
				}
			}
			next := *stagePtr
			mu.Unlock()
			if setClip != "" {
				_ = dev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]struct {
					Type string `json:"type"`
				} `json:"questions"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			st := *stagePtr
			mu.Unlock()

			ans := make(map[string]any)
			if _, isCrop := req.Questions["risky"]; isCrop {
				ans["risky"] = map[string]any{"type": "noul", "noul": 0.02}
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price", "top_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						v := 0.05
						if count > 1 {
							v = 0.90
						}
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": v}
					case "product_sheet":
						v := 0.02
						if sheetMode {
							v = 0.95
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "sheet_share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.30, "bottom": 0.34, "left": 0.68, "right": 0.75}, "confidence": 0.90}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pid := "1729482716253647995"
			if strings.Contains(r.URL.String(), "ZSMgal2") {
				pid = "1729482716253647996"
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/" + pid}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})
		return jevSrv, &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}}
	}

	t.Run("captures_two_extra_gallery_photos_for_pending_and_final_items", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		var pdpSwipes int
		fakeDev := fake.NewDevice("SER-P13-A", "Pixel")
		dev := &galleryTestDevice{Device: fakeDev}
		imgPrimary := makeGalleryScreenImage(40, 80, 120, 10)
		imgGal1 := makeGalleryScreenImage(200, 50, 50, 10)
		imgGal2 := makeGalleryScreenImage(50, 200, 50, 10)
		dev.shotFn = func() (image.Image, error) {
			mu.Lock()
			st := stage
			sw := pdpSwipes
			mu.Unlock()
			if st == "product" {
				switch sw % 3 {
				case 1:
					return imgGal1, nil
				case 2:
					return imgGal2, nil
				}
			}
			return imgPrimary, nil
		}
		dev.swipeErrFn = func(from, to screen.Point, _ time.Duration) error {
			mu.Lock()
			if stage == "product" {
				pdpSwipes++
			}
			mu.Unlock()
			return nil
		}

		jevSrv, resolver := setupGalleryTest(t, false, 2, dev, &stage, &mu)
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P13-A",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: resolver,
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 2, MaxScrolls: 2})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 2 {
			t.Fatalf("expected 2 items, got %d", len(res.Items))
		}
		if err := AssertItemScreenshots(res.Items, out.RunDir); err != nil {
			t.Fatalf("AssertItemScreenshots failed: %v", err)
		}
		for idx, item := range res.Items {
			wantPrimary := fmt.Sprintf("item-%d-product.png", idx+1)
			if item.ProductScreenshot.File != wantPrimary {
				t.Fatalf("item %d primary screenshot altered: got %q want %q", idx+1, item.ProductScreenshot.File, wantPrimary)
			}
			if len(item.ExtraScreenshots) != 2 {
				t.Fatalf("item %d expected 2 extraScreenshots, got %d: %+v", idx+1, len(item.ExtraScreenshots), item.ExtraScreenshots)
			}
			for gIdx, es := range item.ExtraScreenshots {
				wantFile := fmt.Sprintf("product-%02d-gallery-%d.png", idx+1, gIdx+1)
				if es.File != wantFile {
					t.Fatalf("item %d extra[%d] file = %q, want %q", idx+1, gIdx, es.File, wantFile)
				}
				if es.Width != 1080 || es.Height != 2400 || es.Step < 1 || len(es.SHA256) != 64 {
					t.Fatalf("item %d extra[%d] invalid metadata: %+v", idx+1, gIdx, es)
				}
				info, statErr := os.Stat(filepath.Join(out.RunDir, es.File))
				if statErr != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("item %d extra[%d] file stat=%v mode=%v", idx+1, gIdx, statErr, info)
				}
			}
		}
		// Verify horizontal swipe coordinates (x: 0.80 -> 0.20, y: 0.30 on 1080x2400 -> 864 -> 216, y=720).
		dev.mu.Lock()
		swipes := append([]fake.Action(nil), dev.swipeEvents...)
		dev.mu.Unlock()
		if len(swipes) != 4 {
			t.Fatalf("expected 4 gallery swipes across 2 items, got %d", len(swipes))
		}
		for _, sw := range swipes {
			if sw.P.X != 864 || sw.To.X != 216 || sw.P.Y != 720 || sw.To.Y != 720 {
				t.Fatalf("unexpected full-screen gallery swipe coords: %+v", sw)
			}
		}
	})

	t.Run("half_sheet_uses_y_048_and_identical_gallery_stops_early_ignoring_statusbar", func(t *testing.T) {
		var mu sync.Mutex
		stage := "search"
		var pdpSwipes int
		fakeDev := fake.NewDevice("SER-P13-B", "Pixel")
		dev := &galleryTestDevice{Device: fakeDev}
		imgPrimary := makeGalleryScreenImage(40, 80, 120, 10)
		// Same gallery pixels (40,80,120), different status-bar clock pixel (statusR=200)!
		imgSameGalleryDiffStatus := makeGalleryScreenImage(40, 80, 120, 200)
		dev.shotFn = func() (image.Image, error) {
			mu.Lock()
			sw := pdpSwipes
			mu.Unlock()
			if sw > 0 {
				return imgSameGalleryDiffStatus, nil
			}
			return imgPrimary, nil
		}
		dev.swipeErrFn = func(from, to screen.Point, _ time.Duration) error {
			mu.Lock()
			if stage == "product" {
				pdpSwipes++
			}
			mu.Unlock()
			return nil
		}

		jevSrv, resolver := setupGalleryTest(t, true, 1, dev, &stage, &mu)
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P13-B",
			Device:       dev,
			Jev:          jevClient,
			LinkResolver: resolver,
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone, got %s: %s", out.Status, out.Reason)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items[0].ExtraScreenshots) != 0 {
			t.Fatalf("expected 0 extraScreenshots on 1-photo listing, got %+v", res.Items[0].ExtraScreenshots)
		}
		dev.mu.Lock()
		swipes := append([]fake.Action(nil), dev.swipeEvents...)
		dev.mu.Unlock()
		// Should stop early after 1 swipe when frame 1 == primary gallery crop!
		if len(swipes) != 1 {
			t.Fatalf("expected early stop after 1 swipe, got %d swipes", len(swipes))
		}
		// Half-sheet y=0.48 -> 1152 on 2400px screen.
		if swipes[0].P.X != 864 || swipes[0].To.X != 216 || swipes[0].P.Y != 1152 || swipes[0].To.Y != 1152 {
			t.Fatalf("unexpected half-sheet gallery swipe coords: %+v", swipes[0])
		}
	})

	t.Run("swipe_or_screenshot_error_fails_open", func(t *testing.T) {
		for _, mode := range []string{"swipe_err", "screenshot_err"} {
			t.Run(mode, func(t *testing.T) {
				var mu sync.Mutex
				stage := "search"
				var pdpSwipes int
				fakeDev := fake.NewDevice("SER-P13-ERR", "Pixel")
				dev := &galleryTestDevice{Device: fakeDev}
				imgPrimary := makeGalleryScreenImage(40, 80, 120, 10)
				dev.shotFn = func() (image.Image, error) {
					mu.Lock()
					sw := pdpSwipes
					mu.Unlock()
					if mode == "screenshot_err" && sw > 0 {
						return nil, errors.New("adb screencap transient failure")
					}
					return imgPrimary, nil
				}
				dev.swipeErrFn = func(from, to screen.Point, _ time.Duration) error {
					mu.Lock()
					if stage == "product" {
						pdpSwipes++
						if mode == "swipe_err" {
							mu.Unlock()
							return errors.New("adb swipe transient failure")
						}
					}
					mu.Unlock()
					return nil
				}

				jevSrv, resolver := setupGalleryTest(t, false, 1, dev, &stage, &mu)
				defer jevSrv.Close()

				jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
				out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
					Serial:       "SER-P13-ERR",
					Device:       dev,
					Jev:          jevClient,
					LinkResolver: resolver,
					LaunchMode:   LaunchNever,
					RunDir:       t.TempDir(),
					Sleep:        func(context.Context, time.Duration) error { return nil },
				}, TiktokShopLinksParams{Keyword: "fone", Count: 1, MaxScrolls: 1})
				if err != nil {
					t.Fatalf("RunTikTokShopLinks: %v", err)
				}
				if !out.Success || out.Status != StatusDone {
					t.Fatalf("expected fail-open StatusDone on %s, got %s: %s", mode, out.Status, out.Reason)
				}
				res := out.Result.(*TiktokShopLinksResult)
				if len(res.Items) != 1 || res.Items[0].ProductID != "1729482716253647995" {
					t.Fatalf("expected primary item preserved, got %+v", res.Items)
				}
				if res.Items[0].ProductScreenshot.File != "item-1-product.png" {
					t.Fatalf("primary screenshot altered: %+v", res.Items[0].ProductScreenshot)
				}
				if len(res.Items[0].ExtraScreenshots) != 0 {
					t.Fatalf("expected 0 extraScreenshots on error, got %+v", res.Items[0].ExtraScreenshots)
				}
				if err := AssertItemScreenshots(res.Items, out.RunDir); err != nil {
					t.Fatalf("AssertItemScreenshots: %v", err)
				}
			})
		}
	})
}

func TestTikTokSingleCardShareCopyFailureIsolation(t *testing.T) {
	runIsolationScenario := func(
		t *testing.T,
		brokenShare map[CardPosition]bool,
		brokenCopy map[CardPosition]bool,
		count int,
	) (*RunOutput, []CardPosition) {
		t.Helper()
		var mu sync.Mutex
		stage := "search"
		var currentPos CardPosition
		var openedHistory []CardPosition

		fakeDev := fake.NewDevice("SER-P2B", "Pixel")
		setScr := func(s string) {
			el := []screen.Element{}
			switch s {
			case "search":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "Search", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "search_typed":
				el = []screen.Element{{Ref: 1, Role: screen.RoleInput, Label: "tapete", Content: "tapete", Hint: "Search", Bounds: screen.Rect{X: 100, Y: 120, W: 700, H: 100}}}
			case "product":
				el = []screen.Element{{Ref: 2, Role: screen.RoleButton, Label: "Share", Bounds: screen.Rect{X: 840, Y: 110, W: 90, H: 90}}}
			case "share":
				el = []screen.Element{{Ref: 3, Role: screen.RoleButton, Label: "Copy link", Bounds: screen.Rect{X: 90, Y: 1820, W: 180, H: 160}}}
			}
			fakeDev.SetScreen(&screen.Screen{
				Width: 1080, Height: 2400, Orientation: "portrait",
				App:      screen.App{ID: TikTokPackage, Name: "TikTok"},
				Elements: el,
			})
		}
		setScr(stage)

		posForTap := func(p screen.Point) CardPosition {
			if p.Y < 1380 {
				if p.X < 540 {
					return CardTopLeft
				}
				return CardTopRight
			}
			if p.X < 540 {
				return CardBottomLeft
			}
			return CardBottomRight
		}

		fakeDev.OnInput(func(a fake.Action) {
			if a.Kind == "set_clipboard" {
				return
			}
			var setClip string
			mu.Lock()
			switch stage {
			case "search":
				if a.Kind == "type" && a.Text == "tapete" {
					stage = "search_typed"
				}
			case "search_typed":
				if a.Kind == "key" && a.Text == "enter" {
					stage = "grid"
				}
			case "grid":
				if a.Kind == "tap" {
					currentPos = posForTap(a.P)
					openedHistory = append(openedHistory, currentPos)
					stage = "product"
				}
			case "product":
				if a.Kind == "tap" {
					if !brokenShare[currentPos] {
						stage = "share"
					}
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "grid"
				}
			case "share":
				if a.Kind == "tap" {
					if !brokenCopy[currentPos] {
						setClip = fmt.Sprintf("https://vt.tiktok.com/ZSMp2b_%s/", currentPos)
						stage = "product"
					}
				} else if a.Kind == "key" && a.Text == "back" {
					stage = "product"
				}
			}
			next := stage
			mu.Unlock()
			if setClip != "" {
				_ = fakeDev.SetClipboard(context.Background(), setClip)
			}
			setScr(next)
		})

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ans["confirm"] = map[string]any{"type": "noul", "noul": 0.95}
			} else {
				for qName, qSpec := range req.Questions {
					switch qName {
					case "page":
						ch := "results_grid"
						if st == "search" || st == "search_typed" {
							ch = "search_input"
						} else if st == "product" || st == "share" {
							ch = "product_detail"
						}
						ans[qName] = map[string]any{"type": "choice", "choice": ch, "confidence": 0.96, "probabilities": map[string]float64{ch: 0.96}}
					case "field_has_keyword":
						v := 0.01
						if st == "search_typed" || st == "grid" {
							v = 0.96
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "top_left_price", "top_right_price", "bottom_left_price", "bottom_right_price":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "top_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "top_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.25, "bottom": 0.55, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "bottom_left_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.60, "bottom": 0.90, "left": 0.04, "right": 0.48}, "confidence": 0.90}
					case "bottom_right_card":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.60, "bottom": 0.90, "left": 0.52, "right": 0.96}, "confidence": 0.90}
					case "share_open", "copy_link_present":
						v := 0.01
						if st == "share" {
							v = 0.97
						}
						ans[qName] = map[string]any{"type": "noul", "noul": v}
					case "share_icon_present":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.95}
					case "share_icon":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.04, "bottom": 0.08, "left": 0.78, "right": 0.86}, "confidence": 0.92}
					case "copy_link":
						ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.76, "bottom": 0.82, "left": 0.08, "right": 0.25}, "confidence": 0.90}
					case "relevant":
						ans[qName] = map[string]any{"type": "noul", "noul": 0.93}
					default:
						if qSpec.Type == "box" {
							ans[qName] = map[string]any{"type": "box", "box": map[string]float64{"top": 0.6, "bottom": 0.9, "left": 0.1, "right": 0.4}, "confidence": 0.05}
						} else {
							ans[qName] = map[string]any{"type": "noul", "noul": 0.01}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-preview", "answers": ans})
		}))
		defer jevSrv.Close()

		linkRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pid := "1729482716253648000"
			switch {
			case strings.Contains(r.URL.String(), string(CardTopLeft)):
				pid = "1729482716253648001"
			case strings.Contains(r.URL.String(), string(CardTopRight)):
				pid = "1729482716253648002"
			case strings.Contains(r.URL.String(), string(CardBottomLeft)):
				pid = "1729482716253648003"
			case strings.Contains(r.URL.String(), string(CardBottomRight)):
				pid = "1729482716253648004"
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/view/product/" + pid}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})

		jevClient, err := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		if err != nil {
			t.Fatalf("NewJevClient: %v", err)
		}
		out, err := RunTikTokShopLinks(context.Background(), FlowOptions{
			Serial:       "SER-P2B",
			Device:       fakeDev,
			Jev:          jevClient,
			LinkResolver: &LinkResolver{Transport: linkRT, Backoff: []time.Duration{time.Millisecond}},
			LaunchMode:   LaunchNever,
			RunDir:       t.TempDir(),
			Sleep:        func(context.Context, time.Duration) error { return nil },
		}, TiktokShopLinksParams{Keyword: "tapete", Count: count, MaxScrolls: 1})
		if err != nil {
			t.Fatalf("RunTikTokShopLinks: %v", err)
		}
		mu.Lock()
		hist := append([]CardPosition(nil), openedHistory...)
		mu.Unlock()
		return out, hist
	}

	t.Run("skips_broken_card_exhausting_shareTaps_and_collects_remaining", func(t *testing.T) {
		out, hist := runIsolationScenario(
			t,
			map[CardPosition]bool{CardTopLeft: true},
			map[CardPosition]bool{},
			2,
		)
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if out.Fallbacks != 0 {
			t.Fatalf("expected 0 takeover fallbacks when skipping 1 broken card, got %d", out.Fallbacks)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 2 {
			t.Fatalf("expected 2 items, got %d: %+v", len(res.Items), res.Items)
		}
		if res.Items[0].Position != CardTopRight || res.Items[1].Position != CardBottomLeft {
			t.Fatalf("expected top_right and bottom_left items, got %+v", res.Items)
		}
		wantHist := []CardPosition{CardTopLeft, CardTopRight, CardBottomLeft}
		if len(hist) != len(wantHist) || hist[0] != wantHist[0] || hist[1] != wantHist[1] || hist[2] != wantHist[2] {
			t.Fatalf("opened history = %v, want %v (broken slot must not be re-opened)", hist, wantHist)
		}
		var sawSkipDecision, sawSkipBack bool
		for _, st := range out.StepLog {
			if strings.Contains(st.Decision, "skipping top_left card (1/2) without usable share/copy") {
				sawSkipDecision = true
			}
			for _, act := range st.Actions {
				if act["type"] == "key" && act["key"] == strings.ToUpper(string(driver.KeyBack)) && act["reason"] == "skip card without usable share/copy" {
					sawSkipBack = true
				}
			}
		}
		if !sawSkipDecision || !sawSkipBack {
			t.Fatalf("expected skip decision (%v) and skip BACK action (%v)", sawSkipDecision, sawSkipBack)
		}
	})

	t.Run("fails_fast_via_miss_when_more_than_two_broken_cards", func(t *testing.T) {
		out, hist := runIsolationScenario(
			t,
			map[CardPosition]bool{CardTopLeft: true, CardTopRight: true, CardBottomLeft: true},
			map[CardPosition]bool{},
			2,
		)
		if out.Success || out.Status != StatusFailed {
			t.Fatalf("expected StatusFailed after exhausting 2-card skip budget, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if !strings.Contains(out.Reason, "takeovers are disabled") || !strings.Contains(out.Reason, "Share icon not usable") {
			t.Fatalf("expected fail-fast miss reason after >2 broken cards, got %q", out.Reason)
		}
		wantHist := []CardPosition{CardTopLeft, CardTopRight, CardBottomLeft}
		if len(hist) != len(wantHist) || hist[0] != wantHist[0] || hist[1] != wantHist[1] || hist[2] != wantHist[2] {
			t.Fatalf("opened history = %v, want %v (should fail on 3rd broken card before touching 4th)", hist, wantHist)
		}
		var skips int
		for _, st := range out.StepLog {
			if strings.Contains(st.Decision, "without usable share/copy") {
				skips++
			}
		}
		if skips != MaxSkippedCards {
			t.Fatalf("expected exactly %d skipped cards before failing fast, got %d", MaxSkippedCards, skips)
		}
	})

	t.Run("skips_card_when_copy_link_clipboard_empty_after_local_retry", func(t *testing.T) {
		out, hist := runIsolationScenario(
			t,
			map[CardPosition]bool{},
			map[CardPosition]bool{CardTopLeft: true},
			1,
		)
		if !out.Success || out.Status != StatusDone {
			t.Fatalf("expected StatusDone, got status=%s success=%v reason=%q", out.Status, out.Success, out.Reason)
		}
		if out.Fallbacks != 0 {
			t.Fatalf("expected 0 takeover fallbacks, got %d", out.Fallbacks)
		}
		res := out.Result.(*TiktokShopLinksResult)
		if len(res.Items) != 1 || res.Items[0].Position != CardTopRight {
			t.Fatalf("expected 1 item from top_right, got %+v", res.Items)
		}
		wantHist := []CardPosition{CardTopLeft, CardTopRight}
		if len(hist) != len(wantHist) || hist[0] != wantHist[0] || hist[1] != wantHist[1] {
			t.Fatalf("opened history = %v, want %v", hist, wantHist)
		}
		var sawCopyMiss, sawSkip bool
		for _, st := range out.StepLog {
			if strings.Contains(st.Decision, "miss 1: clipboard has no fresh link after Copy link") {
				sawCopyMiss = true
			}
			if strings.Contains(st.Decision, "skipping top_left card (1/2) without usable share/copy") {
				sawSkip = true
			}
		}
		if !sawCopyMiss || !sawSkip {
			t.Fatalf("expected local Copy link retry miss (%v) followed by skip (%v)", sawCopyMiss, sawSkip)
		}
	})
}
