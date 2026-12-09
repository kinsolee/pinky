package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/driver/fake"
	"github.com/DIYgod/pinky/internal/policy"
	"github.com/DIYgod/pinky/internal/screen"
)

func newFakeClipboardGateway(t *testing.T, preset policy.Preset) (*Gateway, *fake.Device) {
	t.Helper()
	dev := fake.NewDevice("pixel", "Pixel 9")
	pol := policy.Default()
	if err := pol.SetPreset(preset); err != nil {
		t.Fatal(err)
	}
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

func TestPhoneClipboardRoundTripAndURLPreservation(t *testing.T) {
	ctx := context.Background()
	g, _ := newFakeClipboardGateway(t, policy.PresetPayments)
	s, _ := connect(t, g, "Test clipboard")

	// Empty read.
	res := s.Clipboard(ctx, ClipboardRequest{})
	mustStatus(t, res, StatusSettled)
	if !res.ClipboardRead || res.Clipboard != "" {
		t.Fatalf("empty read: %+v", res)
	}

	// Write & read TikTok short URL and 19-digit canonical URL + URL containing /code/123456.
	for _, sample := range []string{
		"https://vt.tiktok.com/ZS1234567/",
		"https://shop.tiktok.com/view/product/1729485739284756123",
		"https://example.com/code/123456",
	} {
		w := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: sample})
		mustStatus(t, w, StatusSettled)
		r := s.Clipboard(ctx, ClipboardRequest{Action: "read"})
		mustStatus(t, r, StatusSettled)
		if !r.ClipboardRead || r.Clipboard != sample {
			t.Fatalf("round-trip %q got %q", sample, r.Clipboard)
		}
	}

	// OTP code in natural text is masked when HideCodes is enabled.
	w := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: "Your verification code is 482913"})
	mustStatus(t, w, StatusSettled)
	r := s.Clipboard(ctx, ClipboardRequest{Action: "read"})
	mustStatus(t, r, StatusSettled)
	if r.Clipboard != "Your verification code is ••••••" {
		t.Fatalf("expected masked code, got %q", r.Clipboard)
	}

	// History never stores raw clipboard text.
	tasks, err := g.History(ctx, HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range tasks[0].Steps {
		if strings.Contains(st.Text, "ZSTest") || strings.Contains(st.Text, "1729485739284756123") || strings.Contains(st.Text, "482913") ||
			strings.Contains(st.Args, "1729485739284756123") || strings.Contains(st.Args, "482913") {
			t.Fatalf("history leaked clipboard content: %+v", st)
		}
	}
}

func TestPhoneClipboardValidationAndPermissions(t *testing.T) {
	ctx := context.Background()
	g, _ := newFakeClipboardGateway(t, policy.PresetPayments)
	s, _ := connect(t, g, "Test clipboard permissions")

	if res := s.Clipboard(ctx, ClipboardRequest{Action: "clear"}); res.Error != ErrInvalidArgument {
		t.Fatalf("invalid action: %+v", res)
	}
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: strings.Repeat("a", MaxTextLen+1)}); res.Error != ErrInvalidArgument {
		t.Fatalf("too long: %+v", res)
	}

	// Read-only mode blocks write, allows read.
	if err := g.SetReadOnly("pixel", true); err != nil {
		t.Fatal(err)
	}
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: "abc"}); res.Status != StatusBlocked || res.Rule != policy.RuleReadOnly {
		t.Fatalf("read-only write: %+v", res)
	}
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "read"}); res.Status != StatusSettled {
		t.Fatalf("read-only read: %+v", res)
	}
	if err := g.SetReadOnly("pixel", false); err != nil {
		t.Fatal(err)
	}

	// Read-only agent blocks write, allows read.
	g.SetAgentScope(agent.Name, Scope{Mode: ScopeReadOnly})
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: "abc"}); res.Error != ErrScopeDenied {
		t.Fatalf("ScopeReadOnly write: %+v", res)
	}
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "read"}); res.Status != StatusSettled {
		t.Fatalf("ScopeReadOnly read: %+v", res)
	}

	// Watch-only agent blocks both read and write.
	g.SetAgentScope(agent.Name, Scope{Mode: ScopeWatchOnly})
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "read"}); res.Error != ErrScopeDenied {
		t.Fatalf("ScopeWatchOnly read: %+v", res)
	}
	if res := s.Clipboard(ctx, ClipboardRequest{Action: "write", Text: "abc"}); res.Error != ErrScopeDenied {
		t.Fatalf("ScopeWatchOnly write: %+v", res)
	}
}

func TestPhoneClipboardStrictPresetAsksOnce(t *testing.T) {
	ctx := context.Background()
	g, dev := newFakeClipboardGateway(t, policy.PresetCommits)
	if err := dev.SetClipboard(ctx, "https://vt.tiktok.com/ZSStrict1/"); err != nil {
		t.Fatal(err)
	}
	s, _ := connect(t, g, "Strict clipboard")

	done := make(chan *Result, 1)
	go func() { done <- s.Clipboard(ctx, ClipboardRequest{Action: "read"}) }()
	n := waitNeedKind(t, g, NeedApproval)
	if n.Rule != clipboardRule || !n.AllowTask || n.AlwaysAllow {
		t.Fatalf("approval card: %+v", n)
	}
	if err := g.Decide(n.ID, AllowTask, ""); err != nil {
		t.Fatal(err)
	}
	res := <-done
	mustStatus(t, res, StatusSettled)
	if res.Clipboard != "https://vt.tiktok.com/ZSStrict1/" {
		t.Fatalf("got %q", res.Clipboard)
	}

	// Second read in the same task does not ask again.
	res2 := s.Clipboard(ctx, ClipboardRequest{Action: "read"})
	mustStatus(t, res2, StatusSettled)
}

func TestObserveIncludeMeta(t *testing.T) {
	ctx := context.Background()
	g, dev := newFakeClipboardGateway(t, policy.PresetPayments)
	dev.SetScreen(&screen.Screen{
		Width: 1080, Height: 2400,
		App: screen.App{ID: "com.zhiliaoapp.musically", Name: "TikTok"},
		Elements: []screen.Element{
			{Ref: 1, Role: screen.RoleButton, Label: "Share", ID: "com.zhiliaoapp.musically:id/share",
				Bounds: screen.Rect{X: 900, Y: 1200, W: 96, H: 96}, Source: screen.SourceTree,
				Content: "secret-content", Hint: "secret-hint"},
		},
	})
	s, _ := connect(t, g, "Observe meta")

	resDefault := s.Observe(ctx, ObserveRequest{})
	mustStatus(t, resDefault, StatusSettled)
	if resDefault.IncludeMeta {
		t.Fatal("default IncludeMeta should be false")
	}

	resMeta := s.Observe(ctx, ObserveRequest{IncludeMeta: true})
	mustStatus(t, resMeta, StatusSettled)
	if !resMeta.IncludeMeta {
		t.Fatal("IncludeMeta should be true")
	}
}
