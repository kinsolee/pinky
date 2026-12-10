// Package flow implements the native Go phone-automation playbook runtime,
// JEV judgment client, in-memory image processing, link resolver, and the
// tiktok-shop-links state machine directly over Pinky's driver.Device.
package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultJevBaseURL is the default JEV System One API base URL.
	DefaultJevBaseURL = "https://api.typesafe.ai"
	// DefaultJevModel is the default JEV model name.
	DefaultJevModel = "jev-preview"
	// DefaultJevTimeout is the per-attempt HTTP timeout for JEV requests.
	DefaultJevTimeout = 10 * time.Second
	// DefaultJevMaxRetries is the default retry count for retryable failures.
	DefaultJevMaxRetries = 2
	// DefaultJevRetryDelay is the default delay before retrying a failed request.
	DefaultJevRetryDelay = 300 * time.Millisecond

	// JevImageMinEdge is the minimum pixel length of each image side accepted by JEV.
	JevImageMinEdge = 280
	// JevImageMaxEdge is the maximum pixel length of each image side accepted by JEV.
	JevImageMaxEdge = 1568

	jevDangerZoneImagesHeader = "TypeSafe-Danger-Zone-Images"
)

// JevErrorCode identifies a category of JEV client failure.
type JevErrorCode string

// JEV error codes.
const (
	JevErrImagesBlocked JevErrorCode = "JEV_IMAGES_BLOCKED"
	JevErrHTTP          JevErrorCode = "JEV_HTTP"
	JevErrTimeout       JevErrorCode = "JEV_TIMEOUT"
	JevErrNetwork       JevErrorCode = "JEV_NETWORK"
	JevErrBadResponse   JevErrorCode = "JEV_BAD_RESPONSE"
	JevErrImageSize     JevErrorCode = "JEV_IMAGE_SIZE"
	JevErrImageInvalid  JevErrorCode = "JEV_IMAGE_INVALID"
	JevErrConfig        JevErrorCode = "JEV_CONFIG"
	JevErrAborted       JevErrorCode = "JEV_ABORTED"
)

// JevError represents a structured error from the JEV client.
type JevError struct {
	Code      JevErrorCode
	Message   string
	Status    int
	Retryable bool
}

func (e *JevError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// JevEndpoint configures a single JEV API endpoint and bearer key.
type JevEndpoint struct {
	BaseURL string
	APIKey  string
}

// JevConfig configures a JevClient.
type JevConfig struct {
	Primary      JevEndpoint
	Fallback     *JevEndpoint
	Model        string
	Timeout      time.Duration
	MaxRetries   int
	RetryDelay   time.Duration
	HTTPClient   *http.Client
	RoundTripper http.RoundTripper
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
	OnCall       func(JevCallRecord)
}

// JevConfigFromEnv loads JEV settings from FLOW_JEV_* environment variables.
func JevConfigFromEnv() JevConfig {
	return JevConfigFromLookup(os.LookupEnv)
}

// JevConfigFromLookup loads JEV settings from the provided env lookup function.
func JevConfigFromLookup(lookup func(string) (string, bool)) JevConfig {
	get := func(key string) string {
		if v, ok := lookup(key); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	baseURL := get("FLOW_JEV_BASE_URL")
	if baseURL == "" {
		baseURL = DefaultJevBaseURL
	}
	apiKey := get("FLOW_JEV_API_KEY")
	model := get("FLOW_JEV_MODEL")
	if model == "" {
		model = DefaultJevModel
	}
	cfg := JevConfig{
		Primary: JevEndpoint{
			BaseURL: strings.TrimRight(baseURL, "/"),
			APIKey:  apiKey,
		},
		Model:      model,
		Timeout:    DefaultJevTimeout,
		MaxRetries: DefaultJevMaxRetries,
		RetryDelay: DefaultJevRetryDelay,
	}
	fbURL := strings.TrimRight(get("FLOW_JEV_FALLBACK_BASE_URL"), "/")
	fbKey := get("FLOW_JEV_FALLBACK_API_KEY")
	if fbURL != "" && fbKey != "" {
		cfg.Fallback = &JevEndpoint{
			BaseURL: fbURL,
			APIKey:  fbKey,
		}
	}
	return cfg
}

// JevImage is an encoded PNG or JPEG placed into a JEV state, instruction, or
// criteria value and serialized out-of-band in the request's assets map.
type JevImage struct {
	Data   []byte
	Format string // "jpg" or "png"
	Width  int
	Height int
}

// JevQuestion represents a typed JEV question (noul, choice, score, box).
type JevQuestion struct {
	Type         string `json:"type"`
	Instructions any    `json:"instructions,omitempty"`
	Criteria     any    `json:"criteria,omitempty"`
}

// NoulQuestion constructs a noul (probability 0..1) question.
func NoulQuestion(instructions any, criteria ...map[string]any) JevQuestion {
	q := JevQuestion{Type: "noul", Instructions: instructions}
	if len(criteria) > 0 && criteria[0] != nil {
		q.Criteria = criteria[0]
	}
	return q
}

// ChoiceQuestion constructs a multiple-choice question.
func ChoiceQuestion(instructions any, criteria map[string]any) JevQuestion {
	return JevQuestion{Type: "choice", Instructions: instructions, Criteria: criteria}
}

// ScoreQuestion constructs a score question over ordered criteria levels.
func ScoreQuestion(instructions any, criteria []any) JevQuestion {
	return JevQuestion{Type: "score", Instructions: instructions, Criteria: criteria}
}

// BoxQuestion constructs a bounding-box location question.
func BoxQuestion(instructions any) JevQuestion {
	return JevQuestion{Type: "box", Instructions: instructions}
}

// JevBox holds normalized 0..1 bounding box edges from top-left.
type JevBox struct {
	Top    float64 `json:"top"`
	Bottom float64 `json:"bottom"`
	Left   float64 `json:"left"`
	Right  float64 `json:"right"`
}

// RatioPoint is a normalized (0..1) screen coordinate.
type RatioPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// JevBoxCenter returns the clamped (0..1) center point of a JevBox.
func JevBoxCenter(box JevBox) RatioPoint {
	clamp := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return RatioPoint{
		X: clamp((box.Left + box.Right) / 2),
		Y: clamp((box.Top + box.Bottom) / 2),
	}
}

// JevAnswer holds the validated response to a single JevQuestion.
type JevAnswer struct {
	Type          string             `json:"type"`
	Noul          float64            `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Score         float64            `json:"score,omitempty"`
	Box           *JevBox            `json:"box,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

// JevUsage reports token usage returned by the JEV API.
type JevUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// JevRequest is the input to JevClient.Ask.
type JevRequest struct {
	State     any
	Questions map[string]JevQuestion
	Model     string
}

// JevResponse is the validated response returned by JevClient.Ask.
type JevResponse struct {
	Answers   map[string]JevAnswer
	Model     string
	Usage     *JevUsage
	LatencyMs int64
	Attempts  int
	Endpoint  string // "primary" or "fallback"
	Images    int
}

// JevCallRecord captures telemetry emitted to OnCall after each Ask.
type JevCallRecord struct {
	OK        bool
	LatencyMs int64
	Attempts  int
	Endpoint  string
	Questions int
	Images    int
	Usage     *JevUsage
	Error     string
}

// JevClientDescription is a secret-free summary of client configuration.
type JevClientDescription struct {
	Model             string `json:"model"`
	Primary           string `json:"primary,omitempty"`
	Fallback          string `json:"fallback,omitempty"`
	ImagesViaFallback bool   `json:"imagesViaFallback"`
}

// JevClient calls the JEV System One API.
type JevClient struct {
	primary    *JevEndpoint
	fallback   *JevEndpoint
	model      string
	timeout    time.Duration
	maxRetries int
	retryDelay time.Duration
	httpClient *http.Client
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	onCall     func(JevCallRecord)
	secrets    []string

	mu                sync.Mutex
	imagesViaFallback bool
}

// NewJevClient creates a JevClient from cfg, validating endpoint configuration.
func NewJevClient(cfg JevConfig) (*JevClient, error) {
	var primary *JevEndpoint
	if key := strings.TrimSpace(cfg.Primary.APIKey); key != "" {
		base := strings.TrimRight(strings.TrimSpace(cfg.Primary.BaseURL), "/")
		if base == "" {
			base = DefaultJevBaseURL
		}
		primary = &JevEndpoint{BaseURL: base, APIKey: key}
	}
	var fallback *JevEndpoint
	if cfg.Fallback != nil {
		key := strings.TrimSpace(cfg.Fallback.APIKey)
		base := strings.TrimRight(strings.TrimSpace(cfg.Fallback.BaseURL), "/")
		if key != "" && base != "" {
			fallback = &JevEndpoint{BaseURL: base, APIKey: key}
		}
	}
	if primary == nil && fallback == nil {
		return nil, &JevError{
			Code:    JevErrConfig,
			Message: "Jev needs an endpoint with an API key (FLOW_JEV_API_KEY)",
		}
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultJevModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultJevTimeout
	}
	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = DefaultJevMaxRetries
	}
	retryDelay := cfg.RetryDelay
	if retryDelay <= 0 {
		retryDelay = DefaultJevRetryDelay
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: cfg.RoundTripper}
	} else if cfg.RoundTripper != nil && client.Transport == nil {
		cloned := *client
		cloned.Transport = cfg.RoundTripper
		client = &cloned
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}

	var secrets []string
	if primary != nil && primary.APIKey != "" {
		secrets = append(secrets, primary.APIKey)
	}
	if fallback != nil && fallback.APIKey != "" {
		secrets = append(secrets, fallback.APIKey)
	}
	sort.Slice(secrets, func(i, j int) bool {
		return len(secrets[i]) > len(secrets[j])
	})

	return &JevClient{
		primary:           primary,
		fallback:          fallback,
		model:             model,
		timeout:           timeout,
		maxRetries:        maxRetries,
		retryDelay:        retryDelay,
		httpClient:        client,
		now:               nowFn,
		sleep:             sleepFn,
		onCall:            cfg.OnCall,
		secrets:           secrets,
		imagesViaFallback: primary == nil && fallback != nil,
	}, nil
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Describe returns a secret-free summary of the client configuration.
func (c *JevClient) Describe() JevClientDescription {
	c.mu.Lock()
	viaFallback := c.imagesViaFallback
	c.mu.Unlock()
	desc := JevClientDescription{
		Model:             c.model,
		ImagesViaFallback: viaFallback,
	}
	if c.primary != nil {
		desc.Primary = c.primary.BaseURL
	}
	if c.fallback != nil {
		desc.Fallback = c.fallback.BaseURL
	}
	return desc
}

func (c *JevClient) redact(s string) string {
	return RedactSecrets(s, c.secrets...)
}

// RedactSecrets replaces any non-empty secret substrings in s with [REDACTED].
func RedactSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

type jevAsset struct {
	Type       string `json:"type"`
	Format     string `json:"format"`
	DataBase64 string `json:"data_base64"`
}

// BuiltJevBody is the serialized JSON payload and image metadata for a JEV request.
type BuiltJevBody struct {
	Payload     map[string]any
	Images      int
	NeedsImages bool
}

// BuildJevBody builds the JEV request body, replacing *JevImage values with UUID
// strings and collecting them in assets. Exported for tests.
func BuildJevBody(model string, req JevRequest) (BuiltJevBody, error) {
	assets := make(map[*JevImage]string)
	var order []*JevImage

	stateVal, err := serializeJevValue(req.State, assets, &order)
	if err != nil {
		return BuiltJevBody{}, err
	}
	questionsMap := make(map[string]any, len(req.Questions))
	hasBox := false
	for name, q := range req.Questions {
		if q.Type == "box" {
			hasBox = true
		}
		qv, err := serializeJevValue(q, assets, &order)
		if err != nil {
			return BuiltJevBody{}, err
		}
		questionsMap[name] = qv
	}

	payload := map[string]any{
		"model":     model,
		"state":     stateVal,
		"questions": questionsMap,
	}
	if len(order) > 0 {
		assetMap := make(map[string]jevAsset, len(order))
		for _, img := range order {
			ref := assets[img]
			assetMap[ref] = jevAsset{
				Type:       "image",
				Format:     img.Format,
				DataBase64: base64.StdEncoding.EncodeToString(img.Data),
			}
		}
		payload["assets"] = assetMap
	}

	return BuiltJevBody{
		Payload:     payload,
		Images:      len(order),
		NeedsImages: len(order) > 0 || hasBox,
	}, nil
}

func checkJevImage(img *JevImage) error {
	if img == nil || len(img.Data) == 0 {
		return &JevError{Code: JevErrImageInvalid, Message: "Jev image is empty"}
	}
	if img.Format != "jpg" && img.Format != "png" {
		return &JevError{Code: JevErrImageInvalid, Message: fmt.Sprintf("Jev image format must be jpg or png; got %q", img.Format)}
	}
	if img.Width < JevImageMinEdge || img.Width > JevImageMaxEdge || img.Height < JevImageMinEdge || img.Height > JevImageMaxEdge {
		return &JevError{
			Code:    JevErrImageSize,
			Message: fmt.Sprintf("Jev images need both sides within %d..%d px; got %dx%d", JevImageMinEdge, JevImageMaxEdge, img.Width, img.Height),
		}
	}
	return nil
}

func serializeJevValue(v any, assets map[*JevImage]string, order *[]*JevImage) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch val := v.(type) {
	case *JevImage:
		if val == nil {
			return nil, nil
		}
		if ref, ok := assets[val]; ok {
			return ref, nil
		}
		if err := checkJevImage(val); err != nil {
			return nil, err
		}
		ref := uuid.NewString()
		assets[val] = ref
		*order = append(*order, val)
		return ref, nil
	case JevImage:
		copyImg := val
		return serializeJevValue(&copyImg, assets, order)
	case JevQuestion:
		out := map[string]any{"type": val.Type}
		if val.Instructions != nil {
			inst, err := serializeJevValue(val.Instructions, assets, order)
			if err != nil {
				return nil, err
			}
			out["instructions"] = inst
		}
		if val.Criteria != nil {
			crit, err := serializeJevValue(val.Criteria, assets, order)
			if err != nil {
				return nil, err
			}
			out["criteria"] = crit
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			sv, err := serializeJevValue(item, assets, order)
			if err != nil {
				return nil, err
			}
			out[k] = sv
		}
		return out, nil
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			sv, err := serializeJevValue(item, assets, order)
			if err != nil {
				return nil, err
			}
			out[i] = sv
		}
		return out, nil
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			sv, err := serializeJevValue(rv.Index(i).Interface(), assets, order)
			if err != nil {
				return nil, err
			}
			out[i] = sv
		}
		return out, nil
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := fmt.Sprint(iter.Key().Interface())
			sv, err := serializeJevValue(iter.Value().Interface(), assets, order)
			if err != nil {
				return nil, err
			}
			out[k] = sv
		}
		return out, nil
	default:
		return v, nil
	}
}

type rawJevResponse struct {
	Model   string                     `json:"model"`
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   *struct {
		InputTokens  *int `json:"input_tokens"`
		OutputTokens *int `json:"output_tokens"`
	} `json:"usage"`
}

type rawJevAnswer struct {
	Type          *string            `json:"type"`
	Noul          *float64           `json:"noul"`
	Choice        *string            `json:"choice"`
	Score         *float64           `json:"score"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	Box           *struct {
		Top    *float64 `json:"top"`
		Bottom *float64 `json:"bottom"`
		Left   *float64 `json:"left"`
		Right  *float64 `json:"right"`
	} `json:"box"`
}

func isFinite(p *float64) bool {
	return p != nil && !math.IsNaN(*p) && !math.IsInf(*p, 0)
}

// ValidateJevAnswers parses and strictly validates every answer against its question type.
func ValidateJevAnswers(questions map[string]JevQuestion, raw []byte) (map[string]JevAnswer, string, *JevUsage, error) {
	var parsed rawJevResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: "Jev response is not JSON"}
	}
	if parsed.Answers == nil {
		return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: "response has no answers object"}
	}
	out := make(map[string]JevAnswer, len(questions))
	for name, q := range questions {
		rawAns, ok := parsed.Answers[name]
		if !ok || len(bytes.TrimSpace(rawAns)) == 0 || bytes.Equal(bytes.TrimSpace(rawAns), []byte("null")) {
			return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("no answer for question %q", name)}
		}
		var ans rawJevAnswer
		if err := json.Unmarshal(rawAns, &ans); err != nil {
			return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("invalid answer object for question %q", name)}
		}
		typ := q.Type
		if ans.Type != nil && *ans.Type != "" {
			typ = *ans.Type
		}
		if typ != q.Type {
			return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("answer %q is %s, expected %s", name, typ, q.Type)}
		}
		item := JevAnswer{
			Type:          typ,
			Probabilities: ans.Probabilities,
		}
		switch typ {
		case "noul":
			if !isFinite(ans.Noul) {
				return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("noul answer %q has no probability", name)}
			}
			item.Noul = *ans.Noul
		case "choice":
			if ans.Choice == nil || !isFinite(ans.Confidence) {
				return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("choice answer %q is incomplete", name)}
			}
			item.Choice = *ans.Choice
			conf := *ans.Confidence
			item.Confidence = &conf
		case "score":
			if !isFinite(ans.Score) {
				return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("score answer %q has no score", name)}
			}
			item.Score = *ans.Score
			if isFinite(ans.Confidence) {
				conf := *ans.Confidence
				item.Confidence = &conf
			}
		case "box":
			if ans.Box == nil || !isFinite(ans.Box.Top) || !isFinite(ans.Box.Bottom) || !isFinite(ans.Box.Left) || !isFinite(ans.Box.Right) {
				return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("box answer %q has no edges", name)}
			}
			item.Box = &JevBox{
				Top:    *ans.Box.Top,
				Bottom: *ans.Box.Bottom,
				Left:   *ans.Box.Left,
				Right:  *ans.Box.Right,
			}
			if isFinite(ans.Confidence) {
				conf := *ans.Confidence
				item.Confidence = &conf
			}
		default:
			return nil, "", nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("unsupported question type %q", typ)}
		}
		out[name] = item
	}

	var usage *JevUsage
	if parsed.Usage != nil && parsed.Usage.InputTokens != nil {
		outTok := 0
		if parsed.Usage.OutputTokens != nil {
			outTok = *parsed.Usage.OutputTokens
		}
		usage = &JevUsage{
			InputTokens:  *parsed.Usage.InputTokens,
			OutputTokens: outTok,
		}
	}
	return out, parsed.Model, usage, nil
}

// Ask sends a System One request to JEV, handling image headers, primary/fallback
// routing, retries, and response validation.
func (c *JevClient) Ask(ctx context.Context, req JevRequest) (*JevResponse, error) {
	started := c.now()
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.model
	}

	built, err := BuildJevBody(model, req)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(built.Payload)
	if err != nil {
		return nil, &JevError{Code: JevErrBadResponse, Message: fmt.Sprintf("marshal Jev request: %v", err)}
	}
	questionsCount := len(req.Questions)

	c.mu.Lock()
	viaFallback := c.imagesViaFallback
	c.mu.Unlock()

	which := "primary"
	if built.NeedsImages && viaFallback {
		which = "fallback"
	}
	if which == "primary" && c.primary == nil {
		return nil, &JevError{Code: JevErrConfig, Message: "no primary Jev endpoint with an API key for a text-only request"}
	}

	emit := func(rec JevCallRecord) {
		if c.onCall != nil {
			c.onCall(rec)
		}
	}

	attempts := 0
	retries := 0
	for {
		attempts++
		endpoint := c.primary
		if which == "fallback" {
			endpoint = c.fallback
		}

		raw, reqErr := c.attempt(ctx, endpoint, bodyBytes, built.NeedsImages)
		if reqErr == nil {
			answers, respModel, usage, valErr := ValidateJevAnswers(req.Questions, raw)
			if valErr != nil {
				latencyMs := c.now().Sub(started).Milliseconds()
				emit(JevCallRecord{
					OK:        false,
					LatencyMs: latencyMs,
					Attempts:  attempts,
					Endpoint:  which,
					Questions: questionsCount,
					Images:    built.Images,
					Error:     valErr.Error(),
				})
				return nil, valErr
			}
			if respModel == "" {
				respModel = model
			}
			latencyMs := c.now().Sub(started).Milliseconds()
			emit(JevCallRecord{
				OK:        true,
				LatencyMs: latencyMs,
				Attempts:  attempts,
				Endpoint:  which,
				Questions: questionsCount,
				Images:    built.Images,
				Usage:     usage,
			})
			return &JevResponse{
				Answers:   answers,
				Model:     respModel,
				Usage:     usage,
				LatencyMs: latencyMs,
				Attempts:  attempts,
				Endpoint:  which,
				Images:    built.Images,
			}, nil
		}

		if reqErr.Code == JevErrImagesBlocked && which == "primary" && c.fallback != nil {
			c.mu.Lock()
			c.imagesViaFallback = true
			c.mu.Unlock()
			which = "fallback"
			continue
		}

		if reqErr.Retryable && retries < c.maxRetries {
			retries++
			if c.httpClient != nil && (reqErr.Code == JevErrNetwork || reqErr.Code == JevErrTimeout) {
				// Clear dead keep-alive sockets (EOF / reset / timeout) before sleeping and retrying.
				c.httpClient.CloseIdleConnections()
			}
			if sleepErr := c.sleep(ctx, c.retryDelay); sleepErr != nil {
				aborted := &JevError{Code: JevErrAborted, Message: "Jev request aborted"}
				emit(JevCallRecord{
					OK:        false,
					LatencyMs: c.now().Sub(started).Milliseconds(),
					Attempts:  attempts,
					Endpoint:  which,
					Questions: questionsCount,
					Images:    built.Images,
					Error:     aborted.Error(),
				})
				return nil, aborted
			}
			continue
		}

		emit(JevCallRecord{
			OK:        false,
			LatencyMs: c.now().Sub(started).Milliseconds(),
			Attempts:  attempts,
			Endpoint:  which,
			Questions: questionsCount,
			Images:    built.Images,
			Error:     reqErr.Error(),
		})
		return nil, reqErr
	}
}

func (c *JevClient) attempt(ctx context.Context, endpoint *JevEndpoint, body []byte, needsImages bool) ([]byte, *JevError) {
	if ctx.Err() != nil {
		return nil, &JevError{Code: JevErrAborted, Message: "Jev request aborted"}
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint.BaseURL+"/v1/systemone", bytes.NewReader(body))
	if err != nil {
		return nil, &JevError{Code: JevErrNetwork, Message: fmt.Sprintf("Jev request failed: %s", c.redact(err.Error())), Retryable: true}
	}
	httpReq.Header.Set("Authorization", "Bearer "+endpoint.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	if needsImages {
		httpReq.Header.Set(jevDangerZoneImagesHeader, "true")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &JevError{Code: JevErrAborted, Message: "Jev request aborted"}
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, &JevError{Code: JevErrTimeout, Message: fmt.Sprintf("Jev request timed out after %d ms", c.timeout.Milliseconds()), Retryable: true}
		}
		return nil, &JevError{Code: JevErrNetwork, Message: fmt.Sprintf("Jev request failed: %s", c.redact(err.Error())), Retryable: true}
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, &JevError{Code: JevErrAborted, Message: "Jev request aborted"}
		}
		if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, &JevError{Code: JevErrTimeout, Message: fmt.Sprintf("Jev request timed out after %d ms", c.timeout.Milliseconds()), Retryable: true}
		}
		return nil, &JevError{Code: JevErrNetwork, Message: fmt.Sprintf("Jev response read failed: %s", c.redact(readErr.Error())), Retryable: true}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := c.redact(string(raw))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(detail), "images are not turned on") {
			return nil, &JevError{
				Code:    JevErrImagesBlocked,
				Status:  http.StatusBadRequest,
				Message: fmt.Sprintf("%s refused an image/Box request (\"Images are not turned on\"): configure FLOW_JEV_FALLBACK_BASE_URL + FLOW_JEV_FALLBACK_API_KEY", endpoint.BaseURL),
			}
		}
		retryable := resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, &JevError{
			Code:      JevErrHTTP,
			Status:    resp.StatusCode,
			Retryable: retryable,
			Message:   fmt.Sprintf("Jev returned %d: %s", resp.StatusCode, detail),
		}
	}
	return raw, nil
}

// SummarizeJevAnswer formats a JevAnswer for stepLog JSON output with probabilities rounded to 3 decimals.
func SummarizeJevAnswer(ans JevAnswer) map[string]any {
	round3 := func(v float64) float64 {
		return math.Round(v*1000) / 1000
	}
	roundMap := func(m map[string]float64) map[string]float64 {
		if m == nil {
			return map[string]float64{}
		}
		out := make(map[string]float64, len(m))
		for k, v := range m {
			out[k] = round3(v)
		}
		return out
	}
	switch ans.Type {
	case "noul":
		return map[string]any{"noul": round3(ans.Noul)}
	case "choice":
		conf := 0.0
		if ans.Confidence != nil {
			conf = round3(*ans.Confidence)
		}
		return map[string]any{
			"choice":        ans.Choice,
			"confidence":    conf,
			"probabilities": roundMap(ans.Probabilities),
		}
	case "score":
		conf := 0.0
		if ans.Confidence != nil {
			conf = round3(*ans.Confidence)
		}
		return map[string]any{
			"score":         round3(ans.Score),
			"confidence":    conf,
			"probabilities": roundMap(ans.Probabilities),
		}
	case "box":
		var conf any
		if ans.Confidence != nil {
			conf = round3(*ans.Confidence)
		}
		var boxMap map[string]float64
		if ans.Box != nil {
			boxMap = map[string]float64{
				"top":    round3(ans.Box.Top),
				"bottom": round3(ans.Box.Bottom),
				"left":   round3(ans.Box.Left),
				"right":  round3(ans.Box.Right),
			}
		}
		return map[string]any{
			"box":        boxMap,
			"confidence": conf,
		}
	default:
		return map[string]any{}
	}
}
