package flow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultLinkMaxHops is the maximum redirect hops followed per attempt.
	DefaultLinkMaxHops = 5
	// DefaultLinkHopTimeout is the per-hop HTTP timeout.
	DefaultLinkHopTimeout = 8 * time.Second
	// DefaultLinkTotalBudget is the total timeout across retries for resolving one link.
	DefaultLinkTotalBudget = 20 * time.Second
	// DefaultLinkMaxAttempts is the total attempts (1 initial + retries) for transient failures.
	DefaultLinkMaxAttempts = 4

	linkUserAgent = "Mozilla/5.0 (Linux; Android 14) flow-playbook"
)

var (
	rawURLRe          = regexp.MustCompile(`https?://\S+`)
	productIDRe       = regexp.MustCompile(`/product/(\d{6,25})(?:$|[/?#])`)
	sensitiveParamRe  = regexp.MustCompile(`(?i)([?&;,\s])(user_id|sec_user_id|og_info)=[^&#\s,;]*`)
	sensitiveDirectRe = regexp.MustCompile(`(?i)\b(user_id|sec_user_id|og_info)=[^\s&#,;]*`)
)

// ExtractTikTokURL finds the first TikTok HTTPS URL (vt.tiktok.com or *.tiktok.com) in text.
func ExtractTikTokURL(text string) (string, bool) {
	for _, match := range rawURLRe.FindAllString(text, -1) {
		cand := strings.TrimRight(match, `.,);]>"'`)
		parsed, err := url.Parse(cand)
		if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
			continue
		}
		host := strings.ToLower(parsed.Hostname())
		if host == "tiktok.com" || strings.HasSuffix(host, ".tiktok.com") {
			return cand, true
		}
	}
	return "", false
}

// ProductIDFromURL extracts a 6-25 digit TikTok Shop product ID from a URL.
func ProductIDFromURL(rawURL string) (string, bool) {
	if rawURL == "" {
		return "", false
	}
	m := productIDRe.FindStringSubmatch(rawURL)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

// CanonicalProductURL returns the query-stripped canonical TikTok Shop product URL.
func CanonicalProductURL(productID string) string {
	return "https://www.tiktok.com/view/product/" + productID
}

// RedactURL strips query string and fragment from rawURL, keeping scheme + host + path.
func RedactURL(rawURL string) string {
	if parsed, err := url.Parse(rawURL); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host + parsed.Path
	}
	if idx := strings.IndexAny(rawURL, "?#"); idx >= 0 {
		return rawURL[:idx]
	}
	return rawURL
}

// RedactSensitiveText strips query strings from URLs and removes user_id, sec_user_id,
// and og_info parameters from text so logs and unresolved reasons never leak identifiers.
func RedactSensitiveText(s string) string {
	s = rawURLRe.ReplaceAllStringFunc(s, func(match string) string {
		trimmed := strings.TrimRight(match, `.,);]>"'`)
		suffix := match[len(trimmed):]
		return RedactURL(trimmed) + suffix
	})
	s = sensitiveParamRe.ReplaceAllString(s, `$1$2=[REDACTED]`)
	s = sensitiveDirectRe.ReplaceAllString(s, `$1=[REDACTED]`)
	return s
}

// RedirectHop records a single HTTP hop during link resolution.
type RedirectHop struct {
	Attempt int    `json:"attempt"`
	URL     string `json:"url"`
	Ms      int64  `json:"ms"`
	Status  int    `json:"status,omitempty"`
	To      string `json:"to,omitempty"`
	Error   string `json:"error,omitempty"`
	Code    string `json:"code,omitempty"`
}

// LinkResolution is the result of resolving a copied TikTok short link.
type LinkResolution struct {
	URL       string        `json:"url,omitempty"`
	ProductID string        `json:"productId,omitempty"`
	FinalURL  string        `json:"finalUrl,omitempty"`
	Matched   bool          `json:"matched"`
	Attempts  int           `json:"attempts"`
	Ms        int64         `json:"ms"`
	Hops      []RedirectHop `json:"hops"`
	Reason    string        `json:"reason,omitempty"`
}

// LinkResolver resolves TikTok short URLs by manually following up to MaxHops redirects.
type LinkResolver struct {
	Transport   http.RoundTripper
	MaxHops     int
	HopTimeout  time.Duration
	TotalBudget time.Duration
	MaxAttempts int
	Backoff     []time.Duration
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
}

// NewLinkResolver returns a LinkResolver with production defaults (5 hops, 8s per hop).
func NewLinkResolver() *LinkResolver {
	return &LinkResolver{
		MaxHops:     DefaultLinkMaxHops,
		HopTimeout:  DefaultLinkHopTimeout,
		TotalBudget: DefaultLinkTotalBudget,
		MaxAttempts: DefaultLinkMaxAttempts,
		Backoff:     []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second},
	}
}

func (r *LinkResolver) withDefaults() *LinkResolver {
	cp := *r
	if cp.MaxHops <= 0 {
		cp.MaxHops = DefaultLinkMaxHops
	}
	if cp.HopTimeout <= 0 {
		cp.HopTimeout = DefaultLinkHopTimeout
	}
	if cp.TotalBudget <= 0 {
		cp.TotalBudget = DefaultLinkTotalBudget
	}
	if cp.MaxAttempts <= 0 {
		cp.MaxAttempts = DefaultLinkMaxAttempts
	}
	if cp.Backoff == nil {
		cp.Backoff = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	}
	if cp.Now == nil {
		cp.Now = time.Now
	}
	if cp.Sleep == nil {
		cp.Sleep = defaultSleep
	}
	if cp.Transport == nil {
		cp.Transport = &http.Transport{
			DisableKeepAlives: true,
			Proxy:             http.ProxyFromEnvironment,
		}
	}
	return &cp
}

// Resolve chases redirects from rawURL until a 6-25 digit TikTok product ID is found or
// MaxHops / MaxAttempts / TotalBudget are reached.
func (r *LinkResolver) Resolve(ctx context.Context, rawURL string) LinkResolution {
	cfg := r.withDefaults()
	started := cfg.Now()
	hops := []RedirectHop{}

	done := func(res LinkResolution) LinkResolution {
		res.Ms = cfg.Now().Sub(started).Milliseconds()
		res.Hops = hops
		if res.Reason != "" {
			res.Reason = RedactSensitiveText(res.Reason)
		}
		return res
	}

	if id, ok := ProductIDFromURL(rawURL); ok {
		return done(LinkResolution{
			URL:       rawURL,
			ProductID: id,
			FinalURL:  CanonicalProductURL(id),
			Matched:   true,
			Attempts:  0,
		})
	}

	client := &http.Client{
		Transport: cfg.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	lastReason := "no attempt made"
	lastURL := ""
	attempt := 0
	for attempt < cfg.MaxAttempts {
		if attempt > 0 && len(cfg.Backoff) > 0 {
			idx := attempt - 1
			if idx >= len(cfg.Backoff) {
				idx = len(cfg.Backoff) - 1
			}
			wait := cfg.Backoff[idx]
			if cfg.Now().Add(wait).Sub(started) >= cfg.TotalBudget {
				break
			}
			if err := cfg.Sleep(ctx, wait); err != nil {
				lastReason = "aborted during retry backoff"
				return done(LinkResolution{URL: lastURL, Matched: false, Attempts: attempt, Reason: lastReason})
			}
		}
		attempt++
		current := rawURL
		retry := false
		stopped := false

		for hop := 0; hop < cfg.MaxHops; hop++ {
			left := cfg.TotalBudget - cfg.Now().Sub(started)
			if left <= 0 {
				lastReason = fmt.Sprintf("time budget of %d ms spent", cfg.TotalBudget.Milliseconds())
				return done(LinkResolution{URL: lastURL, Matched: false, Attempts: attempt, Reason: lastReason})
			}
			hopLimit := cfg.HopTimeout
			if left < hopLimit {
				hopLimit = left
			}

			rec := RedirectHop{
				Attempt: attempt,
				URL:     RedactURL(current),
			}
			hopStart := cfg.Now()
			status, location, errKind, errCode, err := fetchHop(ctx, client, current, hopLimit)
			rec.Ms = cfg.Now().Sub(hopStart).Milliseconds()

			if err != nil {
				rec.Error = errKind
				rec.Code = errCode
				hops = append(hops, rec)
				if errKind == "timeout" {
					lastReason = fmt.Sprintf("timeout at %s", rec.URL)
				} else {
					lastReason = fmt.Sprintf("network error %s at %s", RedactSensitiveText(errCode), rec.URL)
				}
				if ctx.Err() != nil {
					return done(LinkResolution{URL: lastURL, Matched: false, Attempts: attempt, Reason: "aborted"})
				}
				retry = true
				stopped = true
				break
			}

			rec.Status = status
			if status >= 300 && status < 400 && location != "" {
				base, bErr := url.Parse(current)
				loc, lErr := url.Parse(location)
				if bErr != nil || lErr != nil {
					rec.Error = "status"
					rec.Code = "bad_location"
					hops = append(hops, rec)
					lastReason = fmt.Sprintf("invalid redirect location at %s", rec.URL)
					stopped = true
					break
				}
				nextURL := base.ResolveReference(loc).String()
				rec.To = RedactURL(nextURL)
				hops = append(hops, rec)
				current = nextURL
				lastURL = current
				if id, ok := ProductIDFromURL(current); ok {
					return done(LinkResolution{
						URL:       current,
						ProductID: id,
						FinalURL:  CanonicalProductURL(id),
						Matched:   true,
						Attempts:  attempt,
					})
				}
				continue
			}

			lastURL = current
			rec.Error = "status"
			rec.Code = strconv.Itoa(status)
			hops = append(hops, rec)
			lastReason = fmt.Sprintf("status %d without a redirect at %s", status, rec.URL)
			retry = status == http.StatusTooManyRequests || status >= 500
			stopped = true
			break
		}

		if !stopped {
			lastReason = fmt.Sprintf("more than %d redirects", cfg.MaxHops)
		}
		if !retry {
			return done(LinkResolution{URL: lastURL, Matched: false, Attempts: attempt, Reason: lastReason})
		}
	}

	suffix := "attempts"
	if attempt == 1 {
		suffix = "attempt"
	}
	return done(LinkResolution{
		URL:      lastURL,
		Matched:  false,
		Attempts: attempt,
		Reason:   fmt.Sprintf("%s (after %d %s)", lastReason, attempt, suffix),
	})
}

func fetchHop(ctx context.Context, client *http.Client, targetURL string, timeout time.Duration) (status int, location, errKind, errCode string, err error) {
	hopCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, reqErr := http.NewRequestWithContext(hopCtx, http.MethodGet, targetURL, nil)
	if reqErr != nil {
		return 0, "", "network", reqErr.Error(), reqErr
	}
	req.Header.Set("User-Agent", linkUserAgent)
	req.Header.Set("Accept", "*/*")

	resp, doErr := client.Do(req)
	if doErr != nil {
		if errors.Is(doErr, context.DeadlineExceeded) || errors.Is(hopCtx.Err(), context.DeadlineExceeded) {
			return 0, "", "timeout", "timeout", doErr
		}
		var netErr net.Error
		if errors.As(doErr, &netErr) && netErr.Timeout() {
			return 0, "", "timeout", "timeout", doErr
		}
		return 0, "", "network", doErr.Error(), doErr
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, resp.Header.Get("Location"), "", "", nil
}
