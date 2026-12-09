package flow

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/driver/fake"
	"github.com/DIYgod/pinky/internal/screen"
)

type concurrentObserveDevice struct {
	*fake.Device
	shotEntered    chan struct{}
	obsEntered     chan struct{}
	wakeCalls      atomic.Int32
	obsCancelled   atomic.Bool
	returnBlack    atomic.Bool
	returnShotErr  error
	blockObsOnShot bool
}

func (d *concurrentObserveDevice) Screenshot(ctx context.Context) (image.Image, error) {
	if d.shotEntered != nil {
		select {
		case <-d.shotEntered:
		default:
			close(d.shotEntered)
		}
	}
	if d.obsEntered != nil {
		select {
		case <-d.obsEntered:
		case <-time.After(2 * time.Second):
			return nil, errors.New("Screenshot waited for Observe to start concurrently, timed out (sequential execution?)")
		}
	}
	if d.returnShotErr != nil {
		return nil, d.returnShotErr
	}
	if d.returnBlack.Load() {
		return image.NewRGBA(image.Rect(0, 0, 400, 800)), nil
	}
	return d.Device.Screenshot(ctx)
}

func (d *concurrentObserveDevice) Observe(ctx context.Context, opt driver.ObserveOptions) (*screen.Screen, error) {
	if d.obsEntered != nil {
		select {
		case <-d.obsEntered:
		default:
			close(d.obsEntered)
		}
	}
	if d.shotEntered != nil && !d.blockObsOnShot {
		select {
		case <-d.shotEntered:
		case <-time.After(2 * time.Second):
			return nil, errors.New("Observe waited for Screenshot to start concurrently, timed out")
		}
	}
	if d.blockObsOnShot {
		<-ctx.Done()
		d.obsCancelled.Store(true)
		return nil, ctx.Err()
	}
	return d.Device.Observe(ctx, opt)
}

func (d *concurrentObserveDevice) ScreenOn(context.Context) (bool, error) {
	return !d.returnBlack.Load(), nil
}

func (d *concurrentObserveDevice) Wake(context.Context) error {
	d.wakeCalls.Add(1)
	d.returnBlack.Store(false)
	return nil
}

func TestObserveRunsScreenshotAndTreeConcurrently(t *testing.T) {
	fakeDev := fake.NewDevice("SER-PAR", "Pixel")
	fakeDev.SetScreen(&screen.Screen{
		Width: 1080, Height: 2400, Orientation: "portrait",
		App: screen.App{ID: TikTokPackage, Name: "TikTok"},
	})
	dev := &concurrentObserveDevice{
		Device:      fakeDev,
		shotEntered: make(chan struct{}),
		obsEntered:  make(chan struct{}),
	}

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-preview",
			"answers": map[string]any{
				"page":           map[string]any{"type": "choice", "choice": "results_grid", "confidence": 0.95},
				"consent_dialog": map[string]any{"type": "noul", "noul": 0.01},
			},
		})
	}))
	defer jevSrv.Close()

	jevClient, err := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "k"}})
	if err != nil {
		t.Fatalf("NewJevClient: %v", err)
	}

	rt, err := NewFlowRuntime(FlowOptions{
		Serial:          "SER-PAR",
		Device:          dev,
		Jev:             jevClient,
		AllowedPackages: []string{TikTokPackage},
		LaunchMode:      LaunchNever,
		Sleep:           func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewFlowRuntime: %v", err)
	}

	obs, err := rt.Observe(context.Background(), "pick", map[string]JevQuestion{
		"page": BaseQuestions["page"],
	}, nil)
	if err != nil {
		t.Fatalf("Observe failed: %v", err)
	}
	if obs.App == nil || obs.App.Package != TikTokPackage || obs.Answers["page"].Choice != "results_grid" {
		t.Fatalf("unexpected observation: %+v", obs)
	}
}

func TestObserveCancelsTreeOnScreenshotErrorAndHandlesBlackWake(t *testing.T) {
	t.Run("screenshot_error_cancels_observe", func(t *testing.T) {
		fakeDev := fake.NewDevice("SER-ERR", "Pixel")
		dev := &concurrentObserveDevice{
			Device:         fakeDev,
			shotEntered:    make(chan struct{}),
			obsEntered:     make(chan struct{}),
			returnShotErr:  errors.New("adb screencap failed"),
			blockObsOnShot: true,
		}
		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: "http://127.0.0.1:1", APIKey: "k"}})
		rt, err := NewFlowRuntime(FlowOptions{
			Serial:          "SER-ERR",
			Device:          dev,
			Jev:             jevClient,
			AllowedPackages: []string{TikTokPackage},
			LaunchMode:      LaunchNever,
		})
		if err != nil {
			t.Fatalf("NewFlowRuntime: %v", err)
		}
		if _, err := rt.Observe(context.Background(), "pick", nil, nil); err == nil {
			t.Fatal("expected screenshot error")
		}
		if !dev.obsCancelled.Load() {
			t.Fatal("expected in-flight Observe context to be cancelled on Screenshot error")
		}
	})

	t.Run("black_screen_wakes_and_drains_tree", func(t *testing.T) {
		fakeDev := fake.NewDevice("SER-BLK", "Pixel")
		fakeDev.SetScreen(&screen.Screen{
			Width: 1080, Height: 2400, Orientation: "portrait",
			App: screen.App{ID: TikTokPackage, Name: "TikTok"},
		})
		dev := &concurrentObserveDevice{
			Device: fakeDev,
		}
		dev.returnBlack.Store(true)

		jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "jev-preview",
				"answers": map[string]any{
					"consent_dialog": map[string]any{"type": "noul", "noul": 0.01},
				},
			})
		}))
		defer jevSrv.Close()

		jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: jevSrv.URL, APIKey: "test-key"}})
		rt, err := NewFlowRuntime(FlowOptions{
			Serial:          "SER-BLK",
			Device:          dev,
			Jev:             jevClient,
			AllowedPackages: []string{TikTokPackage},
			LaunchMode:      LaunchNever,
			Sleep:           func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			t.Fatalf("NewFlowRuntime: %v", err)
		}
		obs, err := rt.Observe(context.Background(), "reach_search", nil, nil)
		if err != nil {
			t.Fatalf("Observe after black screen failed: %v", err)
		}
		if dev.wakeCalls.Load() != 1 || obs.Step.Index != 2 {
			t.Fatalf("expected 1 wake and step 2, got wakes=%d step=%d", dev.wakeCalls.Load(), obs.Step.Index)
		}
	})
}

func TestFastPollingDefaultsAndKeepAliveTransport(t *testing.T) {
	if DefaultClipboardPollInterval != 150*time.Millisecond {
		t.Fatalf("DefaultClipboardPollInterval = %v, want 150ms", DefaultClipboardPollInterval)
	}
	if DefaultShareSettleDelay != 1000*time.Millisecond {
		t.Fatalf("DefaultShareSettleDelay = %v, want 1000ms", DefaultShareSettleDelay)
	}

	fakeDev := fake.NewDevice("SER-CB", "Pixel")
	_ = fakeDev.SetClipboard(context.Background(), "https://vt.tiktok.com/old/")
	jevClient, _ := NewJevClient(JevConfig{Primary: JevEndpoint{BaseURL: "http://127.0.0.1:1", APIKey: "k"}})

	var sleepDurations []time.Duration
	polls := 0
	rt, err := NewFlowRuntime(FlowOptions{
		Serial: "SER-CB",
		Device: fakeDev,
		Jev:    jevClient,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleepDurations = append(sleepDurations, d)
			polls++
			if polls == 2 {
				_ = fakeDev.SetClipboard(context.Background(), "https://vt.tiktok.com/new150/")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewFlowRuntime: %v", err)
	}

	if rt.ownTransport == nil || rt.ownTransport.DisableKeepAlives {
		t.Fatalf("expected NewFlowRuntime to install keep-alive http.Transport, got %+v", rt.ownTransport)
	}

	got, err := rt.WaitClipboardChange(context.Background(), "https://vt.tiktok.com/old/")
	if err != nil {
		t.Fatalf("WaitClipboardChange: %v", err)
	}
	if got != "https://vt.tiktok.com/new150/" {
		t.Fatalf("clipboard = %q, want new150", got)
	}
	if len(sleepDurations) != 2 || sleepDurations[0] != 150*time.Millisecond || sleepDurations[1] != 150*time.Millisecond {
		t.Fatalf("expected two 150ms poll sleeps, got %v", sleepDurations)
	}
}
