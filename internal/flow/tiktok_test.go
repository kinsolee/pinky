package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
		if out.Steps != 4 {
			t.Fatalf("expected 4 steps (search, type, results, pick; no open_share transition), got %d", out.Steps)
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
		// Verify card tap sleep is >= 1750ms, Share tap sleep is DefaultShareSettleDelay (1700ms), and Copy link tap sleep is 150ms.
		if len(sleepLog) < 5 {
			t.Fatalf("expected at least 5 sleep calls, got %v", sleepLog)
		}
		if sleepLog[2] < 1750*time.Millisecond {
			t.Fatalf("card tap settle = %v, want >= 1750ms", sleepLog[2])
		}
		if sleepLog[3] != DefaultShareSettleDelay {
			t.Fatalf("Share tap settle = %v, want %v", sleepLog[3], DefaultShareSettleDelay)
		}
		if sleepLog[len(sleepLog)-1] != DefaultClipboardPollInterval {
			t.Fatalf("Copy link tap settle = %v, want %v", sleepLog[len(sleepLog)-1], DefaultClipboardPollInterval)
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
