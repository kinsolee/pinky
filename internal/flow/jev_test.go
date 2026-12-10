package flow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJevConfigFromLookup(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := JevConfigFromLookup(func(k string) (string, bool) {
			if k == "FLOW_JEV_API_KEY" {
				return "secret-key", true
			}
			return "", false
		})
		if cfg.Primary.BaseURL != DefaultJevBaseURL {
			t.Fatalf("BaseURL = %q, want %q", cfg.Primary.BaseURL, DefaultJevBaseURL)
		}
		if cfg.Primary.APIKey != "secret-key" {
			t.Fatalf("APIKey = %q, want secret-key", cfg.Primary.APIKey)
		}
		if cfg.Model != DefaultJevModel {
			t.Fatalf("Model = %q, want %q", cfg.Model, DefaultJevModel)
		}
		if DefaultJevMaxRetries != 2 || cfg.MaxRetries != 2 {
			t.Fatalf("DefaultJevMaxRetries=%d cfg.MaxRetries=%d, want 2", DefaultJevMaxRetries, cfg.MaxRetries)
		}
		if cfg.Fallback != nil {
			t.Fatalf("Fallback = %+v, want nil", cfg.Fallback)
		}
	})

	t.Run("custom_and_fallback", func(t *testing.T) {
		env := map[string]string{
			"FLOW_JEV_BASE_URL":          "https://primary.example.com///",
			"FLOW_JEV_API_KEY":           "key-1",
			"FLOW_JEV_MODEL":             "custom-jev",
			"FLOW_JEV_FALLBACK_BASE_URL": "https://fallback.example.com/",
			"FLOW_JEV_FALLBACK_API_KEY":  "key-2",
		}
		cfg := JevConfigFromLookup(func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		})
		if cfg.Primary.BaseURL != "https://primary.example.com" || cfg.Primary.APIKey != "key-1" {
			t.Fatalf("unexpected primary: %+v", cfg.Primary)
		}
		if cfg.Model != "custom-jev" {
			t.Fatalf("Model = %q, want custom-jev", cfg.Model)
		}
		if cfg.Fallback == nil || cfg.Fallback.BaseURL != "https://fallback.example.com" || cfg.Fallback.APIKey != "key-2" {
			t.Fatalf("unexpected fallback: %+v", cfg.Fallback)
		}
	})
}

func TestBuildJevBodyAndValidation(t *testing.T) {
	img := &JevImage{Data: []byte("fake-jpg-bytes"), Format: "jpg", Width: 576, Height: 1280}
	built, err := BuildJevBody("jev-preview", JevRequest{
		State: map[string]any{"screen": img, "duplicate": img, "keyword": "fone"},
		Questions: map[string]JevQuestion{
			"popup": NoulQuestion("Is popup visible?"),
			"btn":   BoxQuestion("the Search button"),
		},
	})
	if err != nil {
		t.Fatalf("BuildJevBody failed: %v", err)
	}
	if built.Images != 1 || !built.NeedsImages {
		t.Fatalf("unexpected image counts: images=%d needsImages=%v", built.Images, built.NeedsImages)
	}
	state := built.Payload["state"].(map[string]any)
	if state["screen"] == "" || state["screen"] != state["duplicate"] {
		t.Fatalf("expected deduplicated UUID ref, got screen=%v duplicate=%v", state["screen"], state["duplicate"])
	}
	assets := built.Payload["assets"].(map[string]jevAsset)
	asset, ok := assets[state["screen"].(string)]
	if !ok {
		t.Fatalf("asset missing for UUID %v", state["screen"])
	}
	if asset.Type != "image" || asset.Format != "jpg" || asset.DataBase64 != base64.StdEncoding.EncodeToString([]byte("fake-jpg-bytes")) {
		t.Fatalf("unexpected asset: %+v", asset)
	}

	// Box-only without image still needs images header.
	boxOnly, err := BuildJevBody("jev-preview", JevRequest{
		State:     map[string]any{"text": "hello"},
		Questions: map[string]JevQuestion{"b": BoxQuestion("btn")},
	})
	if err != nil || !boxOnly.NeedsImages || boxOnly.Images != 0 {
		t.Fatalf("unexpected box-only body: %+v, err=%v", boxOnly, err)
	}

	// Invalid image size rejected.
	tooSmall := &JevImage{Data: []byte("x"), Format: "png", Width: 200, Height: 400}
	if _, err := BuildJevBody("jev-preview", JevRequest{
		State:     map[string]any{"screen": tooSmall},
		Questions: map[string]JevQuestion{"q": NoulQuestion("?")},
	}); err == nil {
		t.Fatal("expected JEV_IMAGE_SIZE error")
	} else if je := (*JevError)(nil); !errors.As(err, &je) || je.Code != JevErrImageSize {
		t.Fatalf("expected JEV_IMAGE_SIZE, got %v", err)
	}
}

func TestValidateJevAnswers(t *testing.T) {
	questions := map[string]JevQuestion{
		"n": NoulQuestion("noul?"),
		"c": ChoiceQuestion("choice?", map[string]any{"a": "A", "b": "B"}),
		"s": ScoreQuestion("score?", []any{"low", "high"}),
		"b": BoxQuestion("box?"),
	}
	validJSON := []byte(`{
		"model": "jev-preview",
		"answers": {
			"n": {"type": "noul", "noul": 0.0},
			"c": {"type": "choice", "choice": "a", "confidence": 0.92, "probabilities": {"a": 0.92, "b": 0.08}},
			"s": {"type": "score", "score": 1.0, "confidence": 0.8},
			"b": {"type": "box", "box": {"top": 0.1, "bottom": 0.2, "left": 0.3, "right": 0.4}, "confidence": null}
		},
		"usage": {"input_tokens": 100, "output_tokens": 12}
	}`)
	ans, model, usage, err := ValidateJevAnswers(questions, validJSON)
	if err != nil {
		t.Fatalf("ValidateJevAnswers failed: %v", err)
	}
	if model != "jev-preview" || usage == nil || usage.InputTokens != 100 || usage.OutputTokens != 12 {
		t.Fatalf("unexpected metadata: model=%q usage=%+v", model, usage)
	}
	if ans["n"].Noul != 0.0 || ans["c"].Choice != "a" || ans["s"].Score != 1.0 || ans["b"].Confidence != nil {
		t.Fatalf("unexpected parsed answers: %+v", ans)
	}

	badCases := []struct {
		name string
		body string
	}{
		{"missing_answers", `{}`},
		{"missing_question", `{"answers":{"n":{"noul":0.5}}}`},
		{"wrong_type", `{"answers":{"n":{"type":"choice","choice":"a","confidence":0.9}}}`},
		{"missing_noul", `{"answers":{"n":{"type":"noul"}}}`},
		{"missing_choice_conf", `{"answers":{"n":{"noul":0.1},"c":{"choice":"a"},"s":{"score":1},"b":{"box":{"top":0,"bottom":1,"left":0,"right":1}}}}`},
		{"missing_box_edge", `{"answers":{"n":{"noul":0.1},"c":{"choice":"a","confidence":0.9},"s":{"score":1},"b":{"box":{"top":0,"bottom":1,"left":0}}}}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := ValidateJevAnswers(questions, []byte(tc.body)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestJevClientPrimaryFallbackRetryAndRedaction(t *testing.T) {
	primarySecret := "sk-primary-very-secret-123"
	fallbackSecret := "sk-fallback-very-secret-456"

	var primaryCalls atomic.Int32
	var fallbackCalls atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := primaryCalls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+primarySecret {
			t.Fatalf("unexpected auth header: %s", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)

		// First text call returns 429, second succeeds.
		if _, hasAssets := payload["assets"]; !hasAssets && r.Header.Get(jevDangerZoneImagesHeader) == "" {
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("rate limit for " + primarySecret))
				return
			}
			_, _ = w.Write([]byte(`{"answers":{"ok":{"type":"noul","noul":0.9}}}`))
			return
		}
		// Image call refused by primary -> triggers fallback.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`Images are not turned on for key ` + primarySecret))
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := fallbackCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+fallbackSecret {
			t.Fatalf("unexpected fallback auth header")
		}
		if r.Header.Get(jevDangerZoneImagesHeader) != "true" {
			t.Fatalf("missing %s header", jevDangerZoneImagesHeader)
		}
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("upstream 503 " + fallbackSecret))
			return
		}
		_, _ = w.Write([]byte(`{"answers":{"popup":{"type":"noul","noul":0.12}}}`))
	}))
	defer fallbackSrv.Close()

	client, err := NewJevClient(JevConfig{
		Primary:    JevEndpoint{BaseURL: primarySrv.URL, APIKey: primarySecret},
		Fallback:   &JevEndpoint{BaseURL: fallbackSrv.URL, APIKey: fallbackSecret},
		Model:      "jev-preview",
		Timeout:    2 * time.Second,
		MaxRetries: 1,
		RetryDelay: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewJevClient: %v", err)
	}

	// 1. Text-only request retries 429 once and succeeds on primary.
	res1, err := client.Ask(context.Background(), JevRequest{
		State:     map[string]any{"x": 1},
		Questions: map[string]JevQuestion{"ok": NoulQuestion("ok?")},
	})
	if err != nil {
		t.Fatalf("text Ask failed: %v", err)
	}
	if res1.Endpoint != "primary" || res1.Attempts != 2 || res1.Answers["ok"].Noul != 0.9 {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// 2. Image request gets JEV_IMAGES_BLOCKED on primary, switches to fallback, retries 503 once, succeeds.
	img := &JevImage{Data: []byte("pngdata"), Format: "png", Width: 300, Height: 600}
	res2, err := client.Ask(context.Background(), JevRequest{
		State:     map[string]any{"screen": img},
		Questions: map[string]JevQuestion{"popup": NoulQuestion("popup?")},
	})
	if err != nil {
		t.Fatalf("image Ask failed: %v", err)
	}
	if res2.Endpoint != "fallback" || res2.Images != 1 || res2.Answers["popup"].Noul != 0.12 {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	if !client.Describe().ImagesViaFallback {
		t.Fatal("expected ImagesViaFallback to become sticky")
	}

	// 3. Subsequent image request skips primary directly.
	prevPrimary := primaryCalls.Load()
	_, err = client.Ask(context.Background(), JevRequest{
		State:     map[string]any{"screen": img},
		Questions: map[string]JevQuestion{"popup": NoulQuestion("popup?")},
	})
	if err != nil {
		t.Fatalf("second image Ask failed: %v", err)
	}
	if primaryCalls.Load() != prevPrimary {
		t.Fatalf("expected primary to be skipped after sticky fallback")
	}

	// 4. Error redaction test.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad token: " + primarySecret))
	}))
	defer failSrv.Close()
	failClient, err := NewJevClient(JevConfig{
		Primary:    JevEndpoint{BaseURL: failSrv.URL, APIKey: primarySecret},
		MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewJevClient failClient: %v", err)
	}
	_, err = failClient.Ask(context.Background(), JevRequest{
		State:     map[string]any{"x": 1},
		Questions: map[string]JevQuestion{"ok": NoulQuestion("ok?")},
	})
	if err == nil {
		t.Fatal("expected error from 401 server")
	}
	if strings.Contains(err.Error(), primarySecret) {
		t.Fatalf("API key leaked in error: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in error: %s", err.Error())
	}
}

type closeIdleTrackingTransport struct {
	rt         func(*http.Request) (*http.Response, error)
	closeCalls atomic.Int32
}

func (t *closeIdleTrackingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.rt(r)
}

func (t *closeIdleTrackingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
func (e errReader) Close() error             { return nil }

func TestJevClientTransientEOFRetryAndCloseIdle(t *testing.T) {
	t.Run("recovers_after_two_transient_eof_errors_using_default_retries", func(t *testing.T) {
		var attempts atomic.Int32
		var events []string
		tr := &closeIdleTrackingTransport{}
		tr.rt = func(r *http.Request) (*http.Response, error) {
			n := attempts.Add(1)
			events = append(events, "roundtrip")
			switch n {
			case 1:
				return nil, io.EOF
			case 2:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       errReader{err: io.ErrUnexpectedEOF},
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"answers":{"ok":{"type":"noul","noul":0.95}}}`)),
				}, nil
			}
		}

		cfg := JevConfigFromLookup(func(k string) (string, bool) {
			if k == "FLOW_JEV_API_KEY" {
				return "k-eof", true
			}
			return "", false
		})
		cfg.RoundTripper = tr
		cfg.RetryDelay = 1 * time.Millisecond
		cfg.Sleep = func(_ context.Context, _ time.Duration) error {
			events = append(events, "sleep")
			// Verify CloseIdleConnections was already called before sleep.
			if int(tr.closeCalls.Load()) < len(events)/2 {
				t.Fatalf("expected CloseIdleConnections before sleep; events=%v closeCalls=%d", events, tr.closeCalls.Load())
			}
			return nil
		}

		client, err := NewJevClient(cfg)
		if err != nil {
			t.Fatalf("NewJevClient: %v", err)
		}
		res, err := client.Ask(context.Background(), JevRequest{
			State:     map[string]any{"x": 1},
			Questions: map[string]JevQuestion{"ok": NoulQuestion("ok?")},
		})
		if err != nil {
			t.Fatalf("expected recovery on 3rd attempt, got err=%v", err)
		}
		if res.Attempts != 3 || attempts.Load() != 3 {
			t.Fatalf("Attempts = %d (transport %d), want 3", res.Attempts, attempts.Load())
		}
		if tr.closeCalls.Load() != 2 {
			t.Fatalf("CloseIdleConnections calls = %d, want 2", tr.closeCalls.Load())
		}
		if res.Answers["ok"].Noul != 0.95 {
			t.Fatalf("unexpected answer: %+v", res.Answers["ok"])
		}
	})

	t.Run("real_hijacked_eof_exhausts_after_three_attempts", func(t *testing.T) {
		var srvCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srvCalls.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter does not implement http.Hijacker")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("Hijack: %v", err)
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		var lastRec JevCallRecord
		cfg := JevConfigFromLookup(func(k string) (string, bool) {
			switch k {
			case "FLOW_JEV_BASE_URL":
				return srv.URL, true
			case "FLOW_JEV_API_KEY":
				return "k-hijack", true
			default:
				return "", false
			}
		})
		cfg.RetryDelay = 1 * time.Millisecond
		cfg.OnCall = func(rec JevCallRecord) { lastRec = rec }

		client, err := NewJevClient(cfg)
		if err != nil {
			t.Fatalf("NewJevClient: %v", err)
		}
		_, err = client.Ask(context.Background(), JevRequest{
			State:     map[string]any{"x": 1},
			Questions: map[string]JevQuestion{"ok": NoulQuestion("ok?")},
		})
		if err == nil {
			t.Fatal("expected error after exhausting retries")
		}
		var je *JevError
		if !errors.As(err, &je) || je.Code != JevErrNetwork {
			t.Fatalf("expected JevErrNetwork, got %v", err)
		}
		if srvCalls.Load() != 3 || lastRec.Attempts != 3 || lastRec.OK {
			t.Fatalf("expected 3 total attempts on default MaxRetries=2, got srvCalls=%d rec=%+v", srvCalls.Load(), lastRec)
		}
	})
}
