package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/screen"
)

const (
	// DefaultMaxSteps is the default observation budget per playbook run.
	DefaultMaxSteps = 60
	// DefaultTimeBudget is the default total time budget per playbook run.
	DefaultTimeBudget = 360 * time.Second
	// DefaultSettleDelay is the default post-action wait before the next observation.
	DefaultSettleDelay = 450 * time.Millisecond
	// DefaultColdStartDelay is the default wait after launching/waking/restarting an app.
	DefaultColdStartDelay = 1500 * time.Millisecond
	// DefaultShareSettleDelay is the default wait after tapping Share for the panel to slide in.
	DefaultShareSettleDelay = 1700 * time.Millisecond
	// DefaultClipboardPollTimeout is the max wait for clipboard change after tapping Copy link.
	DefaultClipboardPollTimeout = 8 * time.Second
	// DefaultClipboardPollInterval is the polling interval when waiting for clipboard change.
	DefaultClipboardPollInterval = 150 * time.Millisecond

	// ConsentNeedsHuman is the reason prefix when a consent notice cannot be dismissed by BACK + restart.
	ConsentNeedsHuman = "consent_dialog_needs_human"
	// ConsentThreshold is the JEV noul probability above which a screen counts as a consent notice.
	ConsentThreshold = 0.5
	// VisualRiskThreshold is the JEV noul probability above which a visual tap check blocks the tap.
	VisualRiskThreshold = 0.5
)

// LaunchMode controls how FlowRuntime launches the target app at run start.
type LaunchMode string

const (
	// LaunchRestart force-stops (when AppManager is supported) and launches the app before step 1.
	LaunchRestart LaunchMode = "restart"
	// LaunchIfNeeded launches the app only if it is not currently in the foreground.
	LaunchIfNeeded LaunchMode = "if-needed"
	// LaunchNever skips launching the app at start.
	LaunchNever LaunchMode = "never"
)

// RunStatus represents the terminal or running state of a playbook run.
type RunStatus string

const (
	StatusRunning         RunStatus = "running"
	StatusDone            RunStatus = "done"
	StatusFailed          RunStatus = "failed"
	StatusGuardrail       RunStatus = "guardrail"
	StatusBudgetExhausted RunStatus = "budget_exhausted"
	StatusAborted         RunStatus = "aborted"
	StatusError           RunStatus = "error"
)

// CoordSource records where a tap coordinate originated.
type CoordSource string

const (
	CoordTree           CoordSource = "tree"
	CoordJevBox         CoordSource = "jev_box"
	CoordJevBoxMirrored CoordSource = "jev_box_mirrored"
	CoordDerived        CoordSource = "derived"
)

// CoordSources counts executed taps by coordinate source.
type CoordSources struct {
	Tree           int `json:"tree"`
	JevBox         int `json:"jev_box"`
	JevBoxMirrored int `json:"jev_box_mirrored"`
	Derived        int `json:"derived"`
}

func (c *CoordSources) inc(src CoordSource) {
	switch src {
	case CoordTree:
		c.Tree++
	case CoordJevBox:
		c.JevBox++
	case CoordJevBoxMirrored:
		c.JevBoxMirrored++
	case CoordDerived:
		c.Derived++
	}
}

// FlowThresholds holds confidence and probability thresholds for playbook decisions.
type FlowThresholds struct {
	Page        float64 `json:"page"`
	Popup       float64 `json:"popup"`
	Box         float64 `json:"box"`
	BoxGeometry float64 `json:"boxGeometry"`
	Present     float64 `json:"present"`
	VisualRisk  float64 `json:"visualRisk"`
}

// DefaultFlowThresholds returns the calibrated default thresholds.
func DefaultFlowThresholds() FlowThresholds {
	return FlowThresholds{
		Page:        0.85,
		Popup:       0.85,
		Box:         0.6,
		BoxGeometry: 0.15,
		Present:     0.5,
		VisualRisk:  VisualRiskThreshold,
	}
}

// FlowOptions configures a FlowRuntime execution.
type FlowOptions struct {
	Serial                string
	PlaybookID            string
	Params                any
	Device                driver.Device
	Jev                   *JevClient
	LinkResolver          *LinkResolver
	AllowedPackages       []string
	ForbiddenTexts        []string
	Thresholds            *FlowThresholds
	MaxSteps              int
	TimeBudget            time.Duration
	SettleDelay           time.Duration
	ColdStartDelay        time.Duration
	ShareSettleDelay      time.Duration
	ClipboardPollTimeout  time.Duration
	ClipboardPollInterval time.Duration
	LaunchMode            LaunchMode
	RunDir                string
	ResolveLink           func(ctx context.Context, url string) LinkResolution
	Takeover              func(ctx context.Context, intent, why string) (bool, string, error)
	Now                   func() time.Time
	Sleep                 func(context.Context, time.Duration) error
}

// LatencyStats summarizes JEV call latencies in milliseconds.
type LatencyStats struct {
	Total int64 `json:"total"`
	P50   int64 `json:"p50"`
	P90   int64 `json:"p90"`
	Max   int64 `json:"max"`
}

// ModelTokens tracks fallback VLM token usage.
type ModelTokens struct {
	Prompt     int `json:"prompt"`
	Completion int `json:"completion"`
	Total      int `json:"total"`
}

// ForegroundApp describes the active foreground app during a step.
type ForegroundApp struct {
	Package  string `json:"package"`
	Name     string `json:"name,omitempty"`
	Activity string `json:"activity,omitempty"`
}

// StepTreeInfo records UI tree read stats or errors for a step.
type StepTreeInfo struct {
	Elements int    `json:"elements,omitempty"`
	Error    string `json:"error,omitempty"`
	Ms       int64  `json:"ms"`
}

// StepJevInfo records JEV request telemetry and summarized answers for a step.
type StepJevInfo struct {
	LatencyMs int64                     `json:"latencyMs"`
	Attempts  int                       `json:"attempts"`
	Endpoint  string                    `json:"endpoint"`
	Usage     *JevUsage                 `json:"usage,omitempty"`
	Questions []string                  `json:"questions"`
	Answers   map[string]map[string]any `json:"answers"`
}

// StepRecord captures one observation + decision + actions cycle in stepLog.
type StepRecord struct {
	Index      int               `json:"index"`
	At         string            `json:"at"`
	Goal       string            `json:"goal"`
	Screenshot string            `json:"screenshot,omitempty"`
	App        *ForegroundApp    `json:"app"`
	Tree       *StepTreeInfo     `json:"tree,omitempty"`
	Jev        *StepJevInfo      `json:"jev,omitempty"`
	Decision   string            `json:"decision,omitempty"`
	Actions    []map[string]any  `json:"actions"`
	Consent    *ConsentDetection `json:"consent,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// ConsentStop records the consent notice that halted the run.
type ConsentStop struct {
	ConsentDetection
	Screenshot string `json:"screenshot,omitempty"`
}

// RunOutput is the full report written to <runDir>/report.json and stdout (--json),
// compatible with tk-shop-erp parseEscrcpyFlowOutput.
type RunOutput struct {
	Version             int                    `json:"version"`
	Kind                string                 `json:"kind"`
	Playbook            string                 `json:"playbook"`
	Serial              string                 `json:"serial"`
	Status              RunStatus              `json:"status"`
	Success             bool                   `json:"success"`
	Reason              string                 `json:"reason"`
	Steps               int                    `json:"steps"`
	JevCalls            int                    `json:"jevCalls"`
	JevLatencyMs        LatencyStats           `json:"jevLatencyMs"`
	JevTokens           JevUsage               `json:"jevTokens"`
	Fallbacks           int                    `json:"fallbacks"`
	FallbackFailures    int                    `json:"fallbackFailures"`
	ModelCalls          int                    `json:"modelCalls"`
	Tokens              ModelTokens            `json:"tokens"`
	ClipboardReads      []string               `json:"clipboardReads"`
	GuardrailBlocks     int                    `json:"guardrailBlocks"`
	VisualGuardBlocks   int                    `json:"visualGuardBlocks"`
	UnverifiedTaps      int                    `json:"unverifiedTaps"`
	ConsentBlocks       int                    `json:"consentBlocks"`
	LabelMismatchBlocks int                    `json:"labelMismatchBlocks"`
	CoordSources        CoordSources           `json:"coordSources"`
	Consent             *ConsentStop           `json:"consent,omitempty"`
	DurationMs          int64                  `json:"durationMs"`
	RunDir              string                 `json:"runDir,omitempty"`
	ReportPath          string                 `json:"reportPath,omitempty"`
	PID                 int                    `json:"pid"`
	StartedAt           string                 `json:"startedAt"`
	UpdatedAt           string                 `json:"updatedAt,omitempty"`
	FinishedAt          string                 `json:"finishedAt,omitempty"`
	Params              any                    `json:"params,omitempty"`
	AllowedPackages     []string               `json:"allowedPackages"`
	ForbiddenTexts      []string               `json:"forbiddenTexts"`
	Thresholds          FlowThresholds         `json:"thresholds"`
	JevEndpoint         JevClientDescription   `json:"jevEndpoint"`
	QuestionCatalog     map[string]JevQuestion `json:"questionCatalog"`
	Options             map[string]any         `json:"options"`
	StepLog             []StepRecord           `json:"stepLog"`
	Result              any                    `json:"result,omitempty"`
}

// Observation holds the data gathered in a single FlowRuntime.Observe call.
type Observation struct {
	Step    *StepRecord
	Screen  *EncodedScreen
	Tree    *screen.Screen
	App     *ForegroundApp
	Answers map[string]JevAnswer
	Consent ConsentDetection
}

// TapOptions configures FlowRuntime.Tap.
type TapOptions struct {
	SettleDelay  time.Duration
	VisualCheck  string // "auto" or "always"
	Confirm      *JevQuestion
	CoordSource  CoordSource
	ExpectLabels []string
}

type flowStopError struct {
	status RunStatus
	reason string
}

func (e *flowStopError) Error() string { return e.reason }

// ---------------------------------------------------------------------------
// Consent detection (consent.ts)

// ConsentQuestion asks JEV whether a terms/policy/consent dialog is on screen.
var ConsentQuestion = NoulQuestion(
	"Does `screen` show a popup, dialog or banner that asks the user to agree to, accept or acknowledge terms, a policy, a privacy notice or an agreement (for example a policy update notice)?",
	map[string]any{
		"true": map[string]any{
			"what":     "A notice about terms, policies, privacy or an agreement that the user is asked to accept, agree to or acknowledge",
			"examples": []string{`"We updated our Terms of Service" with a Got it button`, `"By continuing to use TikTok you agree to these policies"`, "a privacy or cookie consent banner with Accept or Agree"},
		},
		"false": map[string]any{
			"what":     "No such notice on the screen",
			"examples": []string{"a coupon or discount offer popup", "a product page, a product grid or a search page", "a share panel", "a video feed"},
		},
	},
)

// ConsentStrongTerms mark a consent notice on their own.
var ConsentStrongTerms = []string{
	"agree",
	"consent",
	"continuing to use",
	"concordo",
	"aceito",
	"ao continuar",
	"acepto",
	"al continuar",
	"同意",
	"继续使用即",
}

// ConsentWeakTerms mark a consent notice only together with an acknowledge-style button.
var ConsentWeakTerms = []string{
	"policy",
	"policies",
	"terms",
	"privacy",
	"política",
	"políticas",
	"termos",
	"privacidade",
	"términos",
	"条款",
	"政策",
	"隐私",
	"协议",
}

// ConsentAckLabels are whole button labels that acknowledge a notice.
var ConsentAckLabels = []string{
	"got it",
	"ok",
	"okay",
	"continue",
	"agree",
	"i agree",
	"accept",
	"accept all",
	"i understand",
	"understood",
	"entendi",
	"continuar",
	"concordo",
	"aceitar",
	"aceito",
	"aceptar",
	"acepto",
	"entendido",
	"知道了",
	"我知道了",
	"确定",
	"好的",
	"继续",
	"同意",
	"接受",
	"我同意",
}

// ConsentDetection describes whether a terms/policy/consent notice is present.
type ConsentDetection struct {
	Present     bool     `json:"present"`
	Source      string   `json:"source,omitempty"`
	Term        string   `json:"term,omitempty"`
	Text        string   `json:"text,omitempty"`
	Probability *float64 `json:"probability,omitempty"`
}

func normalizeConsentText(v string) string {
	s := strings.ToLower(norm.NFKC.String(v))
	return strings.Join(strings.Fields(s), " ")
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			return true
		}
	}
	return false
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func containsConsentTerm(normalizedText, term string) bool {
	needle := normalizeConsentText(term)
	if needle == "" {
		return false
	}
	if hasCJK(needle) {
		return strings.Contains(normalizedText, needle)
	}
	searchFrom := 0
	for searchFrom <= len(normalizedText)-len(needle) {
		idx := strings.Index(normalizedText[searchFrom:], needle)
		if idx < 0 {
			return false
		}
		start := searchFrom + idx
		end := start + len(needle)
		leftOK := start == 0
		if !leftOK {
			prev := rune(normalizedText[start-1])
			// Decode full UTF-8 rune before start.
			for _, r := range normalizedText[:start] {
				prev = r
			}
			leftOK = !isWordRune(prev)
		}
		rightOK := end == len(normalizedText)
		if !rightOK {
			for _, r := range normalizedText[end:] {
				rightOK = !isWordRune(r)
				break
			}
		}
		if leftOK && rightOK {
			return true
		}
		searchFrom = start + 1
	}
	return false
}

// DetectConsentInTree checks a screen's UI elements for consent phrases (strong term,
// or weak term plus an acknowledge button).
func DetectConsentInTree(s *screen.Screen) ConsentDetection {
	if s == nil {
		return ConsentDetection{Present: false}
	}
	type labelEntry struct {
		raw  string
		norm string
	}
	var entries []labelEntry
	for _, el := range s.Elements {
		if el.Role == screen.RoleInput || el.Has(screen.StateEditable) {
			continue
		}
		if el.Bounds.Empty() {
			continue
		}
		for _, cand := range []string{el.Label, el.Hint} {
			if strings.TrimSpace(cand) != "" {
				entries = append(entries, labelEntry{raw: cand, norm: normalizeConsentText(cand)})
			}
		}
	}
	for _, e := range entries {
		for _, term := range ConsentStrongTerms {
			if containsConsentTerm(e.norm, term) {
				txt := e.raw
				if len(txt) > 160 {
					txt = txt[:160]
				}
				return ConsentDetection{Present: true, Source: "tree", Term: term, Text: txt}
			}
		}
	}
	hasAck := false
	for _, e := range entries {
		for _, ack := range ConsentAckLabels {
			if e.norm == ack {
				hasAck = true
				break
			}
		}
		if hasAck {
			break
		}
	}
	if !hasAck {
		return ConsentDetection{Present: false}
	}
	for _, e := range entries {
		for _, term := range ConsentWeakTerms {
			if containsConsentTerm(e.norm, term) {
				txt := e.raw
				if len(txt) > 160 {
					txt = txt[:160]
				}
				return ConsentDetection{Present: true, Source: "tree", Term: term, Text: txt}
			}
		}
	}
	return ConsentDetection{Present: false}
}

// DetectConsent combines UI-tree consent detection with a JEV noul probability.
func DetectConsent(s *screen.Screen, probability *float64) ConsentDetection {
	det := DetectConsentInTree(s)
	if det.Present {
		det.Probability = probability
		return det
	}
	if probability != nil && *probability > ConsentThreshold {
		return ConsentDetection{
			Present:     true,
			Source:      "jev",
			Probability: probability,
		}
	}
	return ConsentDetection{
		Present:     false,
		Probability: probability,
	}
}

// DescribeConsent returns a human-readable summary of a ConsentDetection.
func DescribeConsent(d ConsentDetection) string {
	if d.Source == "tree" {
		return fmt.Sprintf("text %q (term %q)", d.Text, d.Term)
	}
	p := 0.0
	if d.Probability != nil {
		p = *d.Probability
	}
	return fmt.Sprintf("Jev %.2f", p)
}

// ---------------------------------------------------------------------------
// Forbidden labels, UI-tree targeting, and visual risk checks

// DefaultForbiddenTexts are labels that automation must never tap.
var DefaultForbiddenTexts = []string{
	"Like",
	"Follow",
	"Add to cart",
	"Buy now",
	"Checkout",
	"Place order",
	"Send",
	"Claim",
	"Subscribe",
	"Message",
	"Chat",
	"Comment",
	"Cart",
	"关注",
	"点赞",
	"加入购物车",
	"立即购买",
	"下单",
	"发送",
	"领取",
	"私信",
	"评论",
	"Seguir",
	"Curtir",
	"Comprar",
	"Adicionar ao carrinho",
	"Añadir al carrinho",
	"Añadir al carrito",
	"Agregar al carrito",
	"Finalizar",
	"Enviar",
	"Resgatar",
	"Mensagem",
	"Mensaje",
	"Conversar",
	"Me gusta",
	"Comentar",
	"Carrinho",
	"Carrito",
	"购物车",
	"Agree",
	"I agree",
	"Accept",
	"Accept all",
	"Concordo",
	"Aceito",
	"Aceitar",
	"Acepto",
	"Aceptar",
	"同意",
	"接受",
	"我同意",
}

// VisualRiskQuestion asks JEV whether the ringed control in a crop is a social/purchase action.
var VisualRiskQuestion = NoulQuestion(
	"Is the control inside the red circle in `crop` a button that likes, follows, comments, sends a message, adds to cart, opens the shopping cart, buys, checks out, claims a coupon or reward, subscribes, or sends to a specific friend, contact or app?",
	map[string]any{
		"true": map[string]any{
			"what":     "A social, messaging, sending or purchase action button",
			"examples": []string{"a heart Like icon", "a Follow or + follow button", "a comment bubble icon", "an Add to cart cart-plus icon", "a Buy now button", "a Claim or Claim all button", "a Send button", "a friend avatar in a share panel", "a TikTok friends, Facebook, SMS or WhatsApp button in a share panel", "a Chat button that messages the seller", "a shopping cart icon that opens the cart"},
		},
		"false": map[string]any{
			"what":     "A navigation, search, close, copy-link, share-panel-opening or content control",
			"examples": []string{"a Copy link button", "a close X button", "a back arrow", "a Search button or search field", "a product card photo or title", "a Shop tab", "a curved-arrow Share icon in a top bar, which only opens the share panel", "an empty area of the page"},
		},
	},
)

var resIDOnlyRe = regexp.MustCompile(`^@\d+$`)

// IsMeaningfulLabel reports whether value names a control rather than an unresolved @id or punctuation.
func IsMeaningfulLabel(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || resIDOnlyRe.MatchString(trimmed) {
		return false
	}
	for _, r := range trimmed {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// MatchForbiddenText returns the first matching forbidden/expected term in label.
func MatchForbiddenText(label string, terms []string) (string, bool) {
	normLabel := normalizeConsentText(label)
	if normLabel == "" {
		return "", false
	}
	for _, term := range terms {
		if containsConsentTerm(normLabel, term) {
			return term, true
		}
	}
	return "", false
}

// LabelMatches reports whether label matches any expected label.
func LabelMatches(label string, expected []string) bool {
	_, ok := MatchForbiddenText(label, expected)
	return ok
}

// LabelMismatch returns labels when none of them matches expected, or nil otherwise.
func LabelMismatch(labels, expected []string) []string {
	if len(expected) == 0 || len(labels) == 0 {
		return nil
	}
	for _, label := range labels {
		if LabelMatches(label, expected) {
			return nil
		}
	}
	return append([]string(nil), labels...)
}

// CenterRegion constrains a target center in normalized 0..1 coordinates.
type CenterRegion struct {
	X *[2]float64
	Y *[2]float64
}

// TreeTarget is a uniquely matched UI-tree element.
type TreeTarget struct {
	Point  RatioPoint
	Label  string
	Bounds screen.Rect
}

// TreeTargetResult is the outcome of FindTreeTarget.
type TreeTargetResult struct {
	Found      *TreeTarget
	Candidates int
	Reason     string
}

// FindTreeTarget locates a uniquely matching UI-tree element inside region.
func FindTreeTarget(s *screen.Screen, expected []string, region CenterRegion) TreeTargetResult {
	if s == nil || len(s.Elements) == 0 {
		return TreeTargetResult{Candidates: 0, Reason: "no UI tree"}
	}
	if s.Width <= 0 || s.Height <= 0 {
		return TreeTargetResult{Candidates: 0, Reason: "UI tree has no size"}
	}
	inRange := func(v float64, r *[2]float64) bool {
		return r == nil || (v >= r[0] && v <= r[1])
	}
	centerRatio := func(b screen.Rect) RatioPoint {
		return RatioPoint{
			X: (float64(b.X) + float64(b.W)/2) / float64(s.Width),
			Y: (float64(b.Y) + float64(b.H)/2) / float64(s.Height),
		}
	}
	containsCenter := func(outer, inner screen.Rect) bool {
		cx := inner.X + inner.W/2
		cy := inner.Y + inner.H/2
		return cx >= outer.X && cx <= outer.X+outer.W && cy >= outer.Y && cy <= outer.Y+outer.H
	}
	isActionRole := func(el screen.Element) bool {
		return el.Role == screen.RoleButton || el.Role == screen.RoleTab || el.Role == screen.RoleLink
	}
	areaOf := func(b screen.Rect) int {
		if b.W <= 0 || b.H <= 0 {
			return 0
		}
		return b.W * b.H
	}

	type candidate struct {
		el    screen.Element
		label string
	}
	var targets []candidate
	for _, el := range s.Elements {
		if el.Bounds.Empty() {
			continue
		}
		if !IsMeaningfulLabel(el.Label) || !LabelMatches(el.Label, expected) {
			continue
		}
		c := centerRatio(el.Bounds)
		if !inRange(c.X, region.X) || !inRange(c.Y, region.Y) {
			continue
		}
		sameIdx := -1
		for i, other := range targets {
			if containsCenter(other.el.Bounds, el.Bounds) || containsCenter(el.Bounds, other.el.Bounds) {
				sameIdx = i
				break
			}
		}
		if sameIdx < 0 {
			targets = append(targets, candidate{el: el, label: el.Label})
		} else {
			cur := targets[sameIdx].el
			if (isActionRole(el) && !isActionRole(cur)) || (isActionRole(el) == isActionRole(cur) && areaOf(el.Bounds) < areaOf(cur.Bounds)) {
				targets[sameIdx] = candidate{el: el, label: el.Label}
			}
		}
	}
	if len(targets) != 1 {
		reason := "no matching element"
		if len(targets) > 1 {
			reason = fmt.Sprintf("%d matching elements", len(targets))
		}
		return TreeTargetResult{Candidates: len(targets), Reason: reason}
	}
	t := targets[0]
	pt := centerRatio(t.el.Bounds)
	clamp := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return TreeTargetResult{
		Found: &TreeTarget{
			Point:  RatioPoint{X: clamp(pt.X), Y: clamp(pt.Y)},
			Label:  t.label,
			Bounds: t.el.Bounds,
		},
		Candidates: 1,
	}
}

// TapCheck is the result of checking UI-tree labels at a tap point against forbidden terms.
type TapCheck struct {
	Verdict   string // "ok", "blocked", "unverified"
	Term      string
	Label     string
	Labels    []string
	Unlabeled bool
}

const (
	buttonAreaShare = 0.03
	groupAreaShare  = 0.10
)

// CheckTapTarget checks UI-tree elements under pt against forbidden terms.
func CheckTapTarget(s *screen.Screen, pt screen.Point, forbidden []string) TapCheck {
	if s == nil || len(s.Elements) == 0 {
		return TapCheck{Verdict: "unverified", Labels: []string{}}
	}
	screenArea := float64(max(1, s.Width*s.Height))
	isSmall := func(b screen.Rect, share float64) bool {
		return float64(b.W*b.H)/screenArea <= share
	}

	var containing []screen.Element
	for _, el := range s.Elements {
		if !el.Bounds.Empty() && el.Bounds.Contains(pt) {
			containing = append(containing, el)
		}
	}
	if len(containing) == 0 {
		return TapCheck{Verdict: "ok", Labels: []string{}, Unlabeled: true}
	}

	var labels []string
	seen := make(map[string]bool)
	addLabel := func(l string) {
		if IsMeaningfulLabel(l) && !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}

	hit := containing[len(containing)-1]
	if isSmall(hit.Bounds, buttonAreaShare) || len(containing) == 1 {
		addLabel(hit.Label)
	}
	for _, el := range containing {
		if isSmall(el.Bounds, buttonAreaShare) {
			addLabel(el.Label)
		}
	}

	for _, l := range labels {
		if term, ok := MatchForbiddenText(l, forbidden); ok {
			return TapCheck{Verdict: "blocked", Term: term, Label: l, Labels: labels}
		}
	}
	if len(labels) > 0 {
		return TapCheck{Verdict: "ok", Labels: labels}
	}

	// Conservative group check for unlabeled icon controls inside an enclosing small container.
	for _, el := range containing {
		if isSmall(el.Bounds, groupAreaShare) && IsMeaningfulLabel(el.Label) {
			if term, ok := MatchForbiddenText(el.Label, forbidden); ok {
				return TapCheck{
					Verdict:   "blocked",
					Term:      term,
					Label:     fmt.Sprintf("unlabeled control beside %q", el.Label),
					Labels:    []string{},
					Unlabeled: true,
				}
			}
		}
	}
	return TapCheck{Verdict: "ok", Labels: []string{}, Unlabeled: true}
}

// ---------------------------------------------------------------------------
// FlowRuntime

// FlowRuntime executes a playbook directly over Pinky's driver.Device and JevClient.
type FlowRuntime struct {
	serial                string
	playbookID            string
	device                driver.Device
	jev                   *JevClient
	linkResolver          *LinkResolver
	ownTransport          *http.Transport
	thresholds            FlowThresholds
	allowed               []string
	forbidden             []string
	maxSteps              int
	timeBudget            time.Duration
	settleDelay           time.Duration
	coldStartDelay        time.Duration
	shareSettleDelay      time.Duration
	clipboardPollTimeout  time.Duration
	clipboardPollInterval time.Duration
	launchMode            LaunchMode
	runDir                string
	reportPath            string
	resolveLinkFn         func(context.Context, string) LinkResolution
	takeoverFn            func(context.Context, string, string) (bool, string, error)
	now                   func() time.Time
	sleep                 func(context.Context, time.Duration) error

	started             time.Time
	deadline            time.Time
	stepLog             []StepRecord
	current             *StepRecord
	questionCatalog     map[string]JevQuestion
	jevLatencies        []int64
	jevTokens           JevUsage
	modelTokens         ModelTokens
	modelCalls          int
	fallbacks           int
	fallbackFailures    int
	clipboardReads      []string
	guardrailBlocks     int
	visualGuardBlocks   int
	unverifiedTaps      int
	consentBlocks       int
	labelMismatchBlocks int
	coordSources        CoordSources
	consentStop         *ConsentStop
	lastConsent         *ConsentDetection
	recoveries          int
	coldRecoveries      int
	relaunches          int
	inAppSeen           bool
	wakes               int
	partial             any
	report              RunOutput
}

// NewFlowRuntime constructs a FlowRuntime from opts.
func NewFlowRuntime(opts FlowOptions) (*FlowRuntime, error) {
	if opts.Device == nil {
		return nil, fmt.Errorf("FlowRuntime requires a non-nil driver.Device")
	}
	if opts.Jev == nil {
		return nil, fmt.Errorf("FlowRuntime requires a non-nil JevClient")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	thresholds := DefaultFlowThresholds()
	if opts.Thresholds != nil {
		thresholds = *opts.Thresholds
	}
	maxSteps := opts.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	timeBudget := opts.TimeBudget
	if timeBudget <= 0 {
		timeBudget = DefaultTimeBudget
	}
	settleDelay := opts.SettleDelay
	if settleDelay <= 0 {
		settleDelay = DefaultSettleDelay
	}
	coldStartDelay := opts.ColdStartDelay
	if coldStartDelay <= 0 {
		coldStartDelay = DefaultColdStartDelay
	}
	shareSettleDelay := opts.ShareSettleDelay
	if shareSettleDelay <= 0 {
		shareSettleDelay = DefaultShareSettleDelay
	}
	clipboardTimeout := opts.ClipboardPollTimeout
	if clipboardTimeout <= 0 {
		clipboardTimeout = DefaultClipboardPollTimeout
	}
	clipboardInterval := opts.ClipboardPollInterval
	if clipboardInterval <= 0 {
		clipboardInterval = DefaultClipboardPollInterval
	}
	launchMode := opts.LaunchMode
	if launchMode == "" {
		launchMode = LaunchRestart
	}
	var ownTransport *http.Transport
	resolver := opts.LinkResolver
	if resolver == nil {
		ownTransport = &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		}
		resolver = NewLinkResolver()
		resolver.Transport = ownTransport
	}

	forbidden := append([]string(nil), DefaultForbiddenTexts...)
	forbidden = append(forbidden, opts.ForbiddenTexts...)
	allowed := append([]string(nil), opts.AllowedPackages...)
	if allowed == nil {
		allowed = []string{}
	}

	started := nowFn()
	var reportPath string
	if opts.RunDir != "" {
		reportPath = filepath.Join(opts.RunDir, "report.json")
	}
	playbookID := opts.PlaybookID
	if playbookID == "" {
		playbookID = "tiktok-shop-links"
	}

	rt := &FlowRuntime{
		serial:                opts.Serial,
		playbookID:            playbookID,
		device:                opts.Device,
		jev:                   opts.Jev,
		linkResolver:          resolver,
		ownTransport:          ownTransport,
		thresholds:            thresholds,
		allowed:               allowed,
		forbidden:             forbidden,
		maxSteps:              maxSteps,
		timeBudget:            timeBudget,
		settleDelay:           settleDelay,
		coldStartDelay:        coldStartDelay,
		shareSettleDelay:      shareSettleDelay,
		clipboardPollTimeout:  clipboardTimeout,
		clipboardPollInterval: clipboardInterval,
		launchMode:            launchMode,
		runDir:                opts.RunDir,
		reportPath:            reportPath,
		resolveLinkFn:         opts.ResolveLink,
		takeoverFn:            opts.Takeover,
		now:                   nowFn,
		sleep:                 sleepFn,
		started:               started,
		deadline:              started.Add(timeBudget),
		stepLog:               []StepRecord{},
		questionCatalog:       make(map[string]JevQuestion),
		clipboardReads:        []string{},
	}

	rt.report = RunOutput{
		Version:         1,
		Kind:            "playbook",
		Playbook:        playbookID,
		Serial:          opts.Serial,
		Status:          StatusRunning,
		Success:         false,
		Reason:          "running",
		PID:             os.Getpid(),
		StartedAt:       started.UTC().Format(time.RFC3339Nano),
		RunDir:          opts.RunDir,
		ReportPath:      reportPath,
		Params:          opts.Params,
		AllowedPackages: allowed,
		ForbiddenTexts:  forbidden,
		Thresholds:      thresholds,
		JevEndpoint:     opts.Jev.Describe(),
		QuestionCatalog: rt.questionCatalog,
		Options: map[string]any{
			"maxSteps":     maxSteps,
			"timeBudgetMs": timeBudget.Milliseconds(),
			"settleMs":     settleDelay.Milliseconds(),
			"launch":       string(launchMode),
		},
		ClipboardReads: []string{},
		StepLog:        []StepRecord{},
	}
	return rt, nil
}

// Run executes fn inside the runtime lifecycle, ensuring report.json is atomically written.
func (rt *FlowRuntime) Run(ctx context.Context, fn func(context.Context, *FlowRuntime) (bool, any, string, error)) *RunOutput {
	if rt.ownTransport != nil {
		defer rt.ownTransport.CloseIdleConnections()
	}
	var out RunOutput
	func() {
		if err := rt.start(ctx); err != nil {
			out = rt.finishError(ctx, err)
			return
		}
		success, res, reason, err := fn(ctx, rt)
		if err != nil {
			out = rt.finishError(ctx, err)
			return
		}
		status := StatusDone
		if !success {
			status = StatusFailed
		}
		out = rt.snapshot(status, success, reason, res)
	}()

	_ = rt.commit(ctx)
	out.FinishedAt = rt.now().UTC().Format(time.RFC3339Nano)
	out.UpdatedAt = out.FinishedAt
	rt.report = out
	_ = rt.Persist()
	return &out
}

func (rt *FlowRuntime) finishError(ctx context.Context, err error) RunOutput {
	var stopErr *flowStopError
	switch {
	case errors.As(err, &stopErr):
		return rt.snapshot(stopErr.status, false, rt.jev.redact(stopErr.reason), rt.partial)
	case ctx.Err() != nil:
		return rt.snapshot(StatusAborted, false, "aborted by caller", rt.partial)
	default:
		return rt.snapshot(StatusError, false, rt.jev.redact(err.Error()), rt.partial)
	}
}

func (rt *FlowRuntime) snapshot(status RunStatus, success bool, reason string, result any) RunOutput {
	out := rt.report
	out.Status = status
	out.Success = success
	out.Reason = reason
	if result != nil {
		out.Result = result
	}
	out.Steps = len(rt.stepLog)
	out.JevCalls = len(rt.jevLatencies)
	out.JevLatencyMs = computeLatencyStats(rt.jevLatencies)
	out.JevTokens = rt.jevTokens
	out.Fallbacks = rt.fallbacks
	out.FallbackFailures = rt.fallbackFailures
	out.ModelCalls = rt.modelCalls
	out.Tokens = rt.modelTokens
	out.ClipboardReads = append([]string(nil), rt.clipboardReads...)
	out.GuardrailBlocks = rt.guardrailBlocks
	out.VisualGuardBlocks = rt.visualGuardBlocks
	out.UnverifiedTaps = rt.unverifiedTaps
	out.ConsentBlocks = rt.consentBlocks
	out.LabelMismatchBlocks = rt.labelMismatchBlocks
	out.CoordSources = rt.coordSources
	out.Consent = rt.consentStop
	out.DurationMs = rt.now().Sub(rt.started).Milliseconds()
	out.StepLog = append([]StepRecord(nil), rt.stepLog...)
	return out
}

func computeLatencyStats(latencies []int64) LatencyStats {
	if len(latencies) == 0 {
		return LatencyStats{}
	}
	sorted := append([]int64(nil), latencies...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var total int64
	for _, v := range sorted {
		total += v
	}
	pct := func(p float64) int64 {
		idx := int(math.Floor(p * float64(len(sorted))))
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		if idx < 0 {
			idx = 0
		}
		return sorted[idx]
	}
	return LatencyStats{
		Total: total,
		P50:   pct(0.5),
		P90:   pct(0.9),
		Max:   sorted[len(sorted)-1],
	}
}

// Persist atomically writes report.json into RunDir via report.json.tmp -> report.json.
func (rt *FlowRuntime) Persist() error {
	if rt.reportPath == "" {
		return nil
	}
	if err := os.MkdirAll(rt.runDir, 0o755); err != nil {
		return err
	}
	cur := rt.snapshot(rt.report.Status, rt.report.Success, rt.report.Reason, rt.report.Result)
	cur.UpdatedAt = rt.now().UTC().Format(time.RFC3339Nano)
	cur.FinishedAt = rt.report.FinishedAt
	raw, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return err
	}
	redacted := rt.jev.redact(string(raw))
	tmp := rt.reportPath + ".tmp"
	if err := writeSecretFile(tmp, []byte(redacted)); err != nil {
		return err
	}
	return os.Rename(tmp, rt.reportPath)
}

func (rt *FlowRuntime) commit(ctx context.Context) error {
	if rt.current == nil {
		return nil
	}
	rt.current = nil
	if ctx.Err() == nil {
		return rt.Persist()
	}
	return nil
}

// Decide appends a decision note to the current step record.
func (rt *FlowRuntime) Decide(note string) {
	if rt.current == nil || note == "" {
		return
	}
	if rt.current.Decision == "" {
		rt.current.Decision = note
	} else {
		rt.current.Decision += "; " + note
	}
}

func (rt *FlowRuntime) addAction(entry map[string]any) map[string]any {
	if rt.current != nil {
		rt.current.Actions = append(rt.current.Actions, entry)
	}
	return entry
}

func (rt *FlowRuntime) checkBudget(ctx context.Context) error {
	if ctx.Err() != nil {
		return &flowStopError{status: StatusAborted, reason: "aborted by caller"}
	}
	if !rt.now().Before(rt.deadline) {
		return &flowStopError{status: StatusBudgetExhausted, reason: fmt.Sprintf("time budget of %d ms exhausted", rt.timeBudget.Milliseconds())}
	}
	return nil
}

func (rt *FlowRuntime) newStep(goal string) (*StepRecord, error) {
	if len(rt.stepLog) >= rt.maxSteps {
		return nil, &flowStopError{status: StatusBudgetExhausted, reason: fmt.Sprintf("step budget of %d exhausted", rt.maxSteps)}
	}
	step := StepRecord{
		Index:   len(rt.stepLog) + 1,
		At:      rt.now().UTC().Format(time.RFC3339Nano),
		Goal:    goal,
		Actions: []map[string]any{},
	}
	rt.stepLog = append(rt.stepLog, step)
	rt.current = &rt.stepLog[len(rt.stepLog)-1]
	return rt.current, nil
}

func (rt *FlowRuntime) isAllowed(pkg string) bool {
	if len(rt.allowed) == 0 {
		return true
	}
	for _, a := range rt.allowed {
		if a == pkg {
			return true
		}
	}
	return false
}

func (rt *FlowRuntime) start(ctx context.Context) error {
	if rt.runDir != "" {
		if err := os.MkdirAll(rt.runDir, 0o755); err != nil {
			return err
		}
	}
	if waker, ok := rt.device.(driver.Waker); ok {
		_ = waker.Wake(ctx)
	}
	if len(rt.allowed) == 0 || rt.launchMode == LaunchNever {
		return nil
	}
	pkg := rt.allowed[0]
	needLaunch := rt.launchMode == LaunchRestart
	if !needLaunch && rt.launchMode == LaunchIfNeeded {
		scr, err := rt.device.Observe(ctx, driver.ObserveOptions{OCR: false})
		if err != nil || scr == nil || !rt.isAllowed(scr.App.ID) {
			needLaunch = true
		}
	}
	if needLaunch {
		if rt.launchMode == LaunchRestart {
			if am, ok := rt.device.(driver.AppManager); ok {
				_ = am.StopApp(ctx, pkg)
			}
		}
		if err := rt.device.Launch(ctx, pkg); err != nil {
			return fmt.Errorf("launch %s: %w", pkg, err)
		}
		if err := rt.sleep(ctx, rt.coldStartDelay); err != nil {
			return err
		}
	}
	return nil
}

// Observe captures a screenshot and reads the UI tree (driver.Device.Observe(OCR:false))
// concurrently, then encodes the screenshot and sends the JEV judgment request while any
// remaining UI tree read finishes.
func (rt *FlowRuntime) Observe(ctx context.Context, goal string, questions map[string]JevQuestion, state map[string]any) (*Observation, error) {
	if err := rt.commit(ctx); err != nil {
		return nil, err
	}
	for {
		if err := rt.checkBudget(ctx); err != nil {
			return nil, err
		}
		step, err := rt.newStep(goal)
		if err != nil {
			return nil, err
		}

		type treeRes struct {
			scr *screen.Screen
			err error
			ms  int64
		}
		obsCtx, cancelObs := context.WithCancel(ctx)
		treeCh := make(chan treeRes, 1)
		go func() {
			t0 := rt.now()
			scr, oErr := rt.device.Observe(obsCtx, driver.ObserveOptions{OCR: false})
			treeCh <- treeRes{scr: scr, err: oErr, ms: rt.now().Sub(t0).Milliseconds()}
		}()

		img, err := rt.device.Screenshot(obsCtx)
		if err != nil {
			cancelObs()
			<-treeCh
			step.Error = fmt.Sprintf("screenshot failed: %v", err)
			return nil, err
		}

		if waker, ok := rt.device.(driver.Waker); ok && rt.wakes < 3 && IsBlackImage(img) {
			<-treeCh
			cancelObs()
			rt.wakes++
			rt.addAction(map[string]any{"type": "wake"})
			if wErr := waker.Wake(ctx); wErr != nil {
				step.Error = fmt.Sprintf("wake failed: %v", wErr)
			}
			_ = rt.commit(ctx)
			if sErr := rt.sleep(ctx, rt.coldStartDelay); sErr != nil {
				return nil, sErr
			}
			continue
		}

		enc, err := EncodeJevScreen(img, DefaultJevScreenMaxEdge)
		if err != nil {
			cancelObs()
			<-treeCh
			step.Error = err.Error()
			return nil, err
		}
		if rt.runDir != "" {
			step.Screenshot = fmt.Sprintf("step-%03d.%s", step.Index, enc.Image.Format)
			if wErr := writeSecretFile(filepath.Join(rt.runDir, step.Screenshot), enc.Image.Data); wErr != nil {
				cancelObs()
				<-treeCh
				return nil, wErr
			}
		}

		asked := make(map[string]JevQuestion, len(questions)+1)
		qNames := make([]string, 0, len(questions)+1)
		for k, q := range questions {
			asked[k] = q
			qNames = append(qNames, k)
			if _, exists := rt.questionCatalog[k]; !exists {
				rt.questionCatalog[k] = q
			}
		}
		asked["consent_dialog"] = ConsentQuestion
		qNames = append(qNames, "consent_dialog")
		sort.Strings(qNames)
		if _, exists := rt.questionCatalog["consent_dialog"]; !exists {
			rt.questionCatalog["consent_dialog"] = ConsentQuestion
		}

		reqState := make(map[string]any, len(state)+1)
		for k, v := range state {
			reqState[k] = v
		}
		reqState["screen"] = enc.Image

		type jevRes struct {
			resp *JevResponse
			err  error
		}
		jevCh := make(chan jevRes, 1)

		go func() {
			resp, jErr := rt.jev.Ask(ctx, JevRequest{State: reqState, Questions: asked})
			jevCh <- jevRes{resp: resp, err: jErr}
		}()

		tr := <-treeCh
		cancelObs()
		jr := <-jevCh

		if tr.err != nil {
			step.Tree = &StepTreeInfo{Error: tr.err.Error(), Ms: tr.ms}
		} else if tr.scr != nil {
			step.Tree = &StepTreeInfo{Elements: len(tr.scr.Elements), Ms: tr.ms}
		}

		var fg *ForegroundApp
		if tr.scr != nil && (tr.scr.App.ID != "" || tr.scr.App.Name != "") {
			fg = &ForegroundApp{Package: tr.scr.App.ID, Name: tr.scr.App.Name}
		}
		step.App = fg

		if jr.err != nil {
			step.Error = rt.jev.redact("Jev failed: " + jr.err.Error())
			return nil, &flowStopError{status: StatusError, reason: step.Error}
		}

		resp := jr.resp
		rt.jevLatencies = append(rt.jevLatencies, resp.LatencyMs)
		if resp.Usage != nil {
			rt.jevTokens.InputTokens += resp.Usage.InputTokens
			rt.jevTokens.OutputTokens += resp.Usage.OutputTokens
		}
		ansSummary := make(map[string]map[string]any, len(resp.Answers))
		for k, a := range resp.Answers {
			ansSummary[k] = SummarizeJevAnswer(a)
		}
		step.Jev = &StepJevInfo{
			LatencyMs: resp.LatencyMs,
			Attempts:  resp.Attempts,
			Endpoint:  resp.Endpoint,
			Usage:     resp.Usage,
			Questions: qNames,
			Answers:   ansSummary,
		}

		if fg == nil || !rt.isAllowed(fg.Package) {
			if fg != nil && fg.Package == "com.android.systemui" {
				settled := rt.waitOutSystemUI(ctx)
				if settled != nil && rt.isAllowed(settled.Package) {
					step.Decision = "transient com.android.systemui overlay had focus; observe again"
					_ = rt.commit(ctx)
					continue
				}
				fg = settled
				step.App = fg
			}
			pkgName := "unknown"
			if fg != nil && fg.Package != "" {
				pkgName = fg.Package
			}
			step.Decision = fmt.Sprintf("foreground %s is not allowed", pkgName)
			if rErr := rt.recoverForeground(ctx, pkgName, step); rErr != nil {
				return nil, rErr
			}
			_ = rt.commit(ctx)
			continue
		}

		rt.inAppSeen = true
		var consentProb *float64
		if cAns, ok := resp.Answers["consent_dialog"]; ok && cAns.Type == "noul" {
			p := cAns.Noul
			consentProb = &p
		}
		consent := DetectConsent(tr.scr, consentProb)
		rt.lastConsent = &consent
		if consent.Present {
			cCopy := consent
			step.Consent = &cCopy
		}

		return &Observation{
			Step:    step,
			Screen:  enc,
			Tree:    tr.scr,
			App:     fg,
			Answers: resp.Answers,
			Consent: consent,
		}, nil
	}
}

func (rt *FlowRuntime) waitOutSystemUI(ctx context.Context) *ForegroundApp {
	for wait := 0; wait < 4; wait++ {
		if wait == 2 {
			rt.addAction(map[string]any{"type": "key", "key": "BACK", "reason": "dismiss com.android.systemui overlay"})
			_ = rt.device.Key(ctx, driver.KeyBack)
		}
		if err := rt.sleep(ctx, time.Second); err != nil {
			return nil
		}
		scr, err := rt.device.Observe(ctx, driver.ObserveOptions{OCR: false})
		if err == nil && scr != nil {
			app := &ForegroundApp{Package: scr.App.ID, Name: scr.App.Name}
			if app.Package != "com.android.systemui" {
				return app
			}
		}
	}
	return nil
}

func (rt *FlowRuntime) recoverForeground(ctx context.Context, fromPkg string, step *StepRecord) error {
	if !rt.inAppSeen && rt.coldRecoveries < 3 {
		rt.coldRecoveries++
	} else {
		rt.recoveries++
		if rt.recoveries > 1 {
			return &flowStopError{status: StatusGuardrail, reason: fmt.Sprintf("foreground left the allowed apps again (%s)", fromPkg)}
		}
	}
	if len(rt.allowed) == 0 {
		return &flowStopError{status: StatusGuardrail, reason: "no allowed packages configured"}
	}
	pkg := rt.allowed[0]
	rt.relaunches++
	step.Actions = append(step.Actions, map[string]any{
		"type":    "recover",
		"from":    fromPkg,
		"package": pkg,
	})
	if err := rt.device.Launch(ctx, pkg); err != nil {
		return err
	}
	return rt.sleep(ctx, max(rt.settleDelay, rt.coldStartDelay))
}

// Tap executes guardrails (consent, foreground from obs, forbidden UI-tree labels,
// expected label match, visual risk check) and taps the screen pixel coordinate.
func (rt *FlowRuntime) Tap(ctx context.Context, obs *Observation, ratio RatioPoint, target string, opts TapOptions) (bool, error) {
	if err := rt.checkBudget(ctx); err != nil {
		return false, err
	}
	coordSrc := opts.CoordSource
	if coordSrc == "" {
		coordSrc = CoordJevBox
	}
	entry := rt.addAction(map[string]any{
		"type":        "tap",
		"target":      target,
		"ratio":       map[string]float64{"x": math.Round(ratio.X*1000) / 1000, "y": math.Round(ratio.Y*1000) / 1000},
		"coordSource": string(coordSrc),
	})

	if obs.Consent.Present {
		rt.consentBlocks++
		rt.guardrailBlocks++
		entry["blocked"] = fmt.Sprintf("terms / policy / consent notice on screen (%s); no taps", DescribeConsent(obs.Consent))
		return false, nil
	}
	if obs.App == nil || !rt.isAllowed(obs.App.Package) {
		pkg := "unknown"
		if obs.App != nil && obs.App.Package != "" {
			pkg = obs.App.Package
		}
		rt.guardrailBlocks++
		entry["blocked"] = fmt.Sprintf("foreground %s is not allowed; tap not executed", pkg)
		return false, nil
	}

	w, h := obs.Screen.SourceWidth, obs.Screen.SourceHeight
	if obs.Tree != nil && obs.Tree.Width > 0 && obs.Tree.Height > 0 {
		w, h = obs.Tree.Width, obs.Tree.Height
	}
	pt := screen.Point{
		X: int(math.Round(ratio.X * float64(w))),
		Y: int(math.Round(ratio.Y * float64(h))),
	}

	check := CheckTapTarget(obs.Tree, pt, rt.forbidden)
	if check.Verdict == "blocked" {
		rt.guardrailBlocks++
		entry["blocked"] = fmt.Sprintf("target %q matches forbidden text %q", check.Label, check.Term)
		return false, nil
	}
	if len(check.Labels) > 0 {
		lim := len(check.Labels)
		if lim > 6 {
			lim = 6
		}
		entry["labels"] = check.Labels[:lim]
	}

	if mismatch := LabelMismatch(check.Labels, opts.ExpectLabels); len(mismatch) > 0 {
		rt.labelMismatchBlocks++
		rt.guardrailBlocks++
		entry["blocked"] = fmt.Sprintf("label mismatch: %v at the point, expected %v", mismatch, opts.ExpectLabels)
		return false, nil
	}

	always := opts.VisualCheck == "always" || opts.Confirm != nil
	if always || check.Verdict == "unverified" || check.Unlabeled {
		risky, prob, confirmed, vErr := rt.visualRiskCheck(ctx, obs.Screen.Source, ratio, opts.Confirm)
		if vErr != nil {
			rt.unverifiedTaps++
			entry["visualCheck"] = map[string]any{"error": vErr.Error()}
			if always {
				entry["blocked"] = "required visual check could not run; tap not executed"
				return false, nil
			}
		} else {
			vc := map[string]any{
				"probability": math.Round(prob*1000) / 1000,
			}
			if confirmed != nil {
				vc["confirmed"] = math.Round(*confirmed*1000) / 1000
			}
			entry["visualCheck"] = vc
			if risky {
				rt.visualGuardBlocks++
				rt.guardrailBlocks++
				entry["blocked"] = fmt.Sprintf("visual check: the control looks like a social / purchase action (p=%.2f)", prob)
				return false, nil
			}
			if confirmed != nil && *confirmed < 0.5 {
				entry["blocked"] = fmt.Sprintf("visual check: the ringed control is not the intended %s (p=%.2f)", target, *confirmed)
				return false, nil
			}
		}
	}

	t0 := rt.now()
	if err := rt.device.Tap(ctx, pt, driver.TapOptions{}); err != nil {
		return false, err
	}
	rt.coordSources.inc(coordSrc)
	entry["ms"] = rt.now().Sub(t0).Milliseconds()

	wait := opts.SettleDelay
	if wait <= 0 {
		wait = rt.settleDelay
	}
	if err := rt.sleep(ctx, wait); err != nil {
		return false, err
	}
	return true, nil
}

func (rt *FlowRuntime) visualRiskCheck(ctx context.Context, img image.Image, ratio RatioPoint, confirm *JevQuestion) (risky bool, prob float64, confirmed *float64, err error) {
	crop, cErr := CropAroundPoint(img, ratio)
	if cErr != nil {
		return false, 0, nil, cErr
	}
	qs := map[string]JevQuestion{
		"risky": VisualRiskQuestion,
	}
	if confirm != nil {
		qs["confirm"] = *confirm
	}
	resp, jErr := rt.jev.Ask(ctx, JevRequest{
		State:     map[string]any{"crop": crop.Image},
		Questions: qs,
	})
	if jErr != nil {
		return false, 0, nil, jErr
	}
	rt.jevLatencies = append(rt.jevLatencies, resp.LatencyMs)
	if resp.Usage != nil {
		rt.jevTokens.InputTokens += resp.Usage.InputTokens
		rt.jevTokens.OutputTokens += resp.Usage.OutputTokens
	}
	p := resp.Answers["risky"].Noul
	var conf *float64
	if confirm != nil {
		v := resp.Answers["confirm"].Noul
		conf = &v
	}
	return p > rt.thresholds.VisualRisk, p, conf, nil
}

// Key sends a navigation or action key, respecting consent and optional foreground guards.
func (rt *FlowRuntime) Key(ctx context.Context, k driver.Key, reason string, guard func(*ForegroundApp) string) (bool, error) {
	if err := rt.checkBudget(ctx); err != nil {
		return false, err
	}
	entry := rt.addAction(map[string]any{
		"type": "key",
		"key":  strings.ToUpper(string(k)),
	})
	if reason != "" {
		entry["reason"] = reason
	}
	if k == driver.KeyEnter && rt.lastConsent != nil && rt.lastConsent.Present {
		rt.consentBlocks++
		rt.guardrailBlocks++
		entry["blocked"] = "ENTER not sent: terms / policy / consent notice on screen"
		return false, nil
	}
	if guard != nil {
		var app *ForegroundApp
		if rt.current != nil {
			app = rt.current.App
		}
		if app == nil || !rt.isAllowed(app.Package) {
			pkg := "unknown"
			if app != nil && app.Package != "" {
				pkg = app.Package
			}
			entry["blocked"] = fmt.Sprintf("%s not sent: foreground %s is not allowed", strings.ToUpper(string(k)), pkg)
			return false, nil
		}
		if refusal := guard(app); refusal != "" {
			entry["blocked"] = fmt.Sprintf("%s not sent: %s", strings.ToUpper(string(k)), refusal)
			return false, nil
		}
	}
	if err := rt.device.Key(ctx, k); err != nil {
		return false, err
	}
	if err := rt.sleep(ctx, rt.settleDelay); err != nil {
		return false, err
	}
	return true, nil
}

// InputText replaces the focused input field's text using TypeOptions{Append: false}.
func (rt *FlowRuntime) InputText(ctx context.Context, text string) error {
	if err := rt.checkBudget(ctx); err != nil {
		return err
	}
	rt.addAction(map[string]any{
		"type": "input_text",
		"text": text,
	})
	if err := rt.device.Type(ctx, text, driver.TypeOptions{Append: false}); err != nil {
		return err
	}
	wait := rt.settleDelay
	if wait > 600*time.Millisecond {
		wait = 600 * time.Millisecond
	}
	return rt.sleep(ctx, wait)
}

// Swipe performs a gesture from normalized `from` to normalized `to`.
func (rt *FlowRuntime) Swipe(ctx context.Context, obs *Observation, from, to RatioPoint, dur time.Duration, reason string) (bool, error) {
	if err := rt.checkBudget(ctx); err != nil {
		return false, err
	}
	entry := rt.addAction(map[string]any{
		"type":       "swipe",
		"from":       from,
		"to":         to,
		"durationMs": dur.Milliseconds(),
	})
	if reason != "" {
		entry["reason"] = reason
	}
	if rt.lastConsent != nil && rt.lastConsent.Present {
		rt.consentBlocks++
		rt.guardrailBlocks++
		entry["blocked"] = "swipe not sent: terms / policy / consent notice on screen"
		return false, nil
	}
	w, h := obs.Screen.SourceWidth, obs.Screen.SourceHeight
	if obs.Tree != nil && obs.Tree.Width > 0 && obs.Tree.Height > 0 {
		w, h = obs.Tree.Width, obs.Tree.Height
	}
	pFrom := screen.Point{
		X: int(math.Round(from.X * float64(w))),
		Y: int(math.Round(from.Y * float64(h))),
	}
	pTo := screen.Point{
		X: int(math.Round(to.X * float64(w))),
		Y: int(math.Round(to.Y * float64(h))),
	}
	if err := rt.device.Swipe(ctx, pFrom, pTo, dur); err != nil {
		return false, err
	}
	if err := rt.sleep(ctx, rt.settleDelay); err != nil {
		return false, err
	}
	return true, nil
}

// RestartApp force-stops (when AppManager is available) and relaunches the allowed app.
func (rt *FlowRuntime) RestartApp(ctx context.Context, reason string) error {
	if err := rt.checkBudget(ctx); err != nil {
		return err
	}
	if len(rt.allowed) == 0 {
		return &flowStopError{status: StatusGuardrail, reason: "no allowed packages configured"}
	}
	pkg := rt.allowed[0]
	rt.addAction(map[string]any{
		"type":    "restart_app",
		"package": pkg,
		"reason":  reason,
	})
	if am, ok := rt.device.(driver.AppManager); ok {
		_ = am.StopApp(ctx, pkg)
	}
	if err := rt.device.Launch(ctx, pkg); err != nil {
		return err
	}
	rt.relaunches++
	return rt.sleep(ctx, rt.coldStartDelay)
}

// StopForConsent records the consent notice that forced the run to stop.
func (rt *FlowRuntime) StopForConsent(obs *Observation) {
	if obs == nil {
		return
	}
	var shot string
	if obs.Step != nil {
		shot = obs.Step.Screenshot
	}
	rt.consentStop = &ConsentStop{
		ConsentDetection: obs.Consent,
		Screenshot:       shot,
	}
}

// resolveLinkOnly resolves a copied short link without mutating runtime step state.
func (rt *FlowRuntime) resolveLinkOnly(ctx context.Context, rawURL string) LinkResolution {
	if rt.resolveLinkFn != nil {
		return rt.resolveLinkFn(ctx, rawURL)
	}
	return rt.linkResolver.Resolve(ctx, rawURL)
}

// recordLinkResolution records link resolution diagnostics on the current step.
func (rt *FlowRuntime) recordLinkResolution(rawURL string, res LinkResolution) {
	entry := map[string]any{
		"type":     "resolve_link",
		"link":     RedactURL(rawURL),
		"ok":       res.Matched,
		"attempts": res.Attempts,
		"ms":       res.Ms,
	}
	if res.URL != "" {
		entry["to"] = RedactURL(res.URL)
	}
	if res.Reason != "" {
		entry["reason"] = RedactSensitiveText(res.Reason)
	}
	if len(res.Hops) > 0 {
		entry["hops"] = res.Hops
	}
	rt.addAction(entry)
}

// ResolveLink resolves a copied short link and records diagnostics on the current step.
func (rt *FlowRuntime) ResolveLink(ctx context.Context, rawURL string) LinkResolution {
	res := rt.resolveLinkOnly(ctx, rawURL)
	rt.recordLinkResolution(rawURL, res)
	return res
}

// ReadClipboard reads the phone clipboard via driver.Clipboard.
func (rt *FlowRuntime) ReadClipboard(ctx context.Context) (string, error) {
	cb, ok := rt.device.(driver.Clipboard)
	if !ok {
		return "", &flowStopError{status: StatusError, reason: "clipboard is unavailable on this device"}
	}
	val, err := cb.Clipboard(ctx)
	if err != nil {
		return "", err
	}
	val = strings.TrimSpace(val)
	rt.clipboardReads = append(rt.clipboardReads, val)
	preview := val
	if len(preview) > 300 {
		preview = preview[:300]
	}
	rt.addAction(map[string]any{
		"type":  "read_clipboard",
		"value": preview,
	})
	return val, nil
}

// WaitClipboardChange polls the clipboard until its value differs from before.
func (rt *FlowRuntime) WaitClipboardChange(ctx context.Context, before string) (string, error) {
	polls := int(math.Ceil(float64(rt.clipboardPollTimeout) / float64(rt.clipboardPollInterval)))
	if polls < 1 {
		polls = 1
	}
	for poll := 1; ; poll++ {
		val, err := rt.ReadClipboard(ctx)
		if err != nil {
			return "", err
		}
		if val != before || poll >= polls {
			return val, nil
		}
		if err := rt.sleep(ctx, rt.clipboardPollInterval); err != nil {
			return "", err
		}
	}
}

// WriteClipboard writes text to the phone clipboard if driver.Clipboard is implemented.
func (rt *FlowRuntime) WriteClipboard(ctx context.Context, text string) (bool, error) {
	cb, ok := rt.device.(driver.Clipboard)
	if !ok {
		return false, nil
	}
	if err := cb.SetClipboard(ctx, text); err != nil {
		return false, err
	}
	rt.addAction(map[string]any{
		"type":  "write_clipboard",
		"value": text,
	})
	return true, nil
}

// SaveProductFrame writes a full-resolution PNG anchor frame to runDir/item-<n>-product.png.
func (rt *FlowRuntime) SaveProductFrame(itemIndex, step int, img image.Image) (ProductScreenshot, error) {
	if rt.runDir == "" {
		return ProductScreenshot{}, fmt.Errorf("SaveProductFrame requires RunDir")
	}
	return SaveProductScreenshot(rt.runDir, itemIndex, step, img)
}

// Takeover invokes an optional fallback takeover handler or stops with StatusFailed.
func (rt *FlowRuntime) Takeover(ctx context.Context, intent, why string) (bool, string, error) {
	if err := rt.checkBudget(ctx); err != nil {
		return false, "", err
	}
	if rt.takeoverFn == nil {
		return false, "", &flowStopError{
			status: StatusFailed,
			reason: fmt.Sprintf("step needs a takeover (%s) but takeovers are disabled", why),
		}
	}
	rt.fallbacks++
	ok, link, err := rt.takeoverFn(ctx, intent, why)
	if err != nil {
		rt.fallbackFailures++
		return false, "", err
	}
	if !ok {
		rt.fallbackFailures++
	}
	return ok, link, nil
}

// Sleep waits for d respecting ctx.
func (rt *FlowRuntime) Sleep(ctx context.Context, d time.Duration) error {
	return rt.sleep(ctx, d)
}
