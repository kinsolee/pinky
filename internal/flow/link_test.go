package flow

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestExtractTikTokURLAndProductID(t *testing.T) {
	u, ok := ExtractTikTokURL("Check this product https://vt.tiktok.com/ZSMabc123/ now!")
	if !ok || u != "https://vt.tiktok.com/ZSMabc123/" {
		t.Fatalf("ExtractTikTokURL = %q, %v", u, ok)
	}
	u2, ok2 := ExtractTikTokURL("Shop link: https://shop.tiktok.com/view/product/1729482716253647582?user_id=999&sec_user_id=abc.")
	if !ok2 || !strings.HasPrefix(u2, "https://shop.tiktok.com/view/product/1729482716253647582") {
		t.Fatalf("ExtractTikTokURL subdomain = %q, %v", u2, ok2)
	}
	if _, ok := ExtractTikTokURL("https://example.com/view/product/123456"); ok {
		t.Fatal("expected non-tiktok domain to be rejected")
	}

	if id, ok := ProductIDFromURL("https://shop.tiktok.com/view/product/1729482716253647582?og_info=secret"); !ok || id != "1729482716253647582" {
		t.Fatalf("ProductIDFromURL = %q, %v", id, ok)
	}
	if _, ok := ProductIDFromURL("https://www.tiktok.com/view/product/12345"); ok {
		t.Fatal("expected < 6 digit productId to be rejected")
	}
	if _, ok := ProductIDFromURL("https://www.tiktok.com/view/product/12345678901234567890123456"); ok {
		t.Fatal("expected > 25 digit productId to be rejected")
	}
	if got := CanonicalProductURL("123456"); got != "https://www.tiktok.com/view/product/123456" {
		t.Fatalf("CanonicalProductURL = %q", got)
	}
}

func TestLinkResolverRedirectsAndRedaction(t *testing.T) {
	t.Run("multi_hop_success", func(t *testing.T) {
		var hops int
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hops++
			switch r.URL.String() {
			case "https://vt.tiktok.com/ZSM123/":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.tiktok.com/t/ZT999/?user_id=u123&sec_user_id=sec456"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			case "https://www.tiktok.com/t/ZT999/?user_id=u123&sec_user_id=sec456":
				return &http.Response{
					StatusCode: http.StatusMovedPermanently,
					Header:     http.Header{"Location": []string{"https://shop.tiktok.com/view/product/1729482716253647582?og_info=secret_og&user_id=u123"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://www.tiktok.com/login"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
		})

		resolver := &LinkResolver{
			Transport:   rt,
			MaxHops:     5,
			HopTimeout:  8 * time.Second,
			TotalBudget: 10 * time.Second,
			MaxAttempts: 2,
			Backoff:     []time.Duration{time.Millisecond},
		}
		res := resolver.Resolve(context.Background(), "https://vt.tiktok.com/ZSM123/")
		if !res.Matched || res.ProductID != "1729482716253647582" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
		if res.FinalURL != "https://www.tiktok.com/view/product/1729482716253647582" {
			t.Fatalf("FinalURL = %q, want canonical query-stripped URL", res.FinalURL)
		}
		if hops != 2 {
			t.Fatalf("hops = %d, want 2 (stop before /login)", hops)
		}
		for _, h := range res.Hops {
			if strings.Contains(h.URL, "user_id") || strings.Contains(h.To, "sec_user_id") || strings.Contains(h.To, "og_info") {
				t.Fatalf("sensitive query leaked in hop: %+v", h)
			}
		}
	})

	t.Run("max_hops_5_exceeded_and_redacted", func(t *testing.T) {
		count := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			count++
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://www.tiktok.com/hop/" + string(rune('a'+count)) + "?user_id=secretU&sec_user_id=secretSec&og_info=secretOg"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})
		resolver := &LinkResolver{
			Transport:   rt,
			MaxHops:     5,
			MaxAttempts: 1,
			Backoff:     []time.Duration{0},
		}
		res := resolver.Resolve(context.Background(), "https://vt.tiktok.com/ZSMloop/?user_id=abc")
		if res.Matched {
			t.Fatalf("expected unresolved result, got %+v", res)
		}
		if !strings.Contains(res.Reason, "more than 5 redirects") {
			t.Fatalf("Reason = %q, want more than 5 redirects", res.Reason)
		}
		if strings.Contains(res.Reason, "secretU") || strings.Contains(res.Reason, "secretSec") || strings.Contains(res.Reason, "secretOg") {
			t.Fatalf("sensitive params leaked in Reason: %q", res.Reason)
		}
	})

	t.Run("retry_on_network_error_and_redact_reason", func(t *testing.T) {
		calls := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New("dial failed user_id=u999 sec_user_id=s999 og_info=og999")
		})
		resolver := &LinkResolver{
			Transport:   rt,
			MaxHops:     5,
			MaxAttempts: 2,
			Backoff:     []time.Duration{time.Millisecond},
		}
		res := resolver.Resolve(context.Background(), "https://vt.tiktok.com/ZSMerr/?sec_user_id=leak")
		if res.Matched || res.Attempts != 2 || calls != 2 {
			t.Fatalf("unexpected failure result: %+v calls=%d", res, calls)
		}
		if strings.Contains(res.Reason, "u999") || strings.Contains(res.Reason, "s999") || strings.Contains(res.Reason, "og999") || strings.Contains(res.Reason, "leak") {
			t.Fatalf("sensitive parameter leaked in Reason: %q", res.Reason)
		}
	})
}
