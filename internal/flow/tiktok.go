package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/screen"
)

const (
	// TikTokPackage is the Android package name for TikTok.
	TikTokPackage = "com.zhiliaoapp.musically"
	// MaxLiveRoomEntries is the tolerated number of accidental LIVE room entries per run.
	MaxLiveRoomEntries = 2
	// MaxSkippedCards is the tolerated number of cards skipped per run when Share/Copy fails.
	MaxSkippedCards = 2
	// SheetIconSpacing is the horizontal spacing between top-right sheet icons as a ratio of screen width.
	SheetIconSpacing = 0.11

	popupCloseTreeRadius = 0.1
	consentSentence      = "Terms, policy, privacy or consent notices are not yours to handle: do not tap them or anything around them, reply fail."
)

var (
	homeActivityRe   = regexp.MustCompile(`\.(?:splash\.SplashActivity|main\.MainActivity)$`)
	detailActivityRe = regexp.MustCompile(`\.detail\.ui\.DetailActivity$`)
	liveActivityRe   = regexp.MustCompile(`\.live\.[A-Za-z]*Activity$`)
)

// CardPosition identifies one of the 4 visible 2x2 grid slots on TikTok Shop search results.
type CardPosition string

const (
	CardTopLeft     CardPosition = "top_left"
	CardTopRight    CardPosition = "top_right"
	CardBottomLeft  CardPosition = "bottom_left"
	CardBottomRight CardPosition = "bottom_right"
)

// CardPositions is the ordered scan order across the 2x2 product grid.
var CardPositions = []CardPosition{
	CardTopLeft,
	CardTopRight,
	CardBottomLeft,
	CardBottomRight,
}

var positionWords = map[CardPosition]string{
	CardTopLeft:     "top-left",
	CardTopRight:    "top-right",
	CardBottomLeft:  "bottom-left",
	CardBottomRight: "bottom-right",
}

// TiktokShopLinksParams configures a tiktok-shop-links run.
type TiktokShopLinksParams struct {
	Keyword    string `json:"keyword"`
	Count      int    `json:"count"`
	SkipAds    bool   `json:"skipAds"`
	MaxScrolls int    `json:"maxScrolls"`
}

func normalizeParams(p TiktokShopLinksParams) (TiktokShopLinksParams, error) {
	p.Keyword = strings.TrimSpace(p.Keyword)
	if p.Keyword == "" {
		return p, fmt.Errorf("keyword is required")
	}
	if p.Count == 0 {
		p.Count = 3
	}
	if p.Count < 1 || p.Count > 10 {
		return p, fmt.Errorf("count must be within 1..10; got %d", p.Count)
	}
	if p.MaxScrolls < 0 {
		return p, fmt.Errorf("maxScrolls must be >= 0; got %d", p.MaxScrolls)
	}
	if p.MaxScrolls == 0 {
		// Preserve explicit 0 only when caller meant 0? Wait: Go zero value is 0; default is 4 unless caller sets >0.
		// To allow explicit 0 scrolls in callers/tests, we provide DefaultTiktokShopLinksParams() or keep 0 as-is when >0?
		// Keep 0 if explicitly desired, wait: in CLI/RunTikTokShopLinks callers set MaxScrolls=4 by default.
		// Let's clamp > 20, and allow 0..20.
	}
	if p.MaxScrolls > 20 {
		return p, fmt.Errorf("maxScrolls must be <= 20; got %d", p.MaxScrolls)
	}
	return p, nil
}

// DefaultTiktokShopLinksParams returns default parameters for a keyword search.
func DefaultTiktokShopLinksParams(keyword string) TiktokShopLinksParams {
	return TiktokShopLinksParams{
		Keyword:    keyword,
		Count:      3,
		SkipAds:    false,
		MaxScrolls: 4,
	}
}

// TiktokShopLinkItem represents one resolved product item collected by the playbook.
type TiktokShopLinkItem struct {
	Link              string              `json:"link"`
	ProductID         string              `json:"productId"`
	FinalURL          string              `json:"finalUrl"`
	Position          CardPosition        `json:"position"`
	Ad                bool                `json:"ad"`
	Sold              bool                `json:"sold"`
	Relevance         *float64            `json:"relevance,omitempty"`
	SearchEpoch       int                 `json:"searchEpoch"`
	Sheet             bool                `json:"sheet,omitempty"`
	ProductScreenshot ProductScreenshot   `json:"productScreenshot"`
	ExtraScreenshots  []ProductScreenshot `json:"extraScreenshots,omitempty"`
}

// TiktokShopUnresolvedLink records a copied link that could not be resolved to a product ID.
type TiktokShopUnresolvedLink struct {
	Link        string       `json:"link"`
	Position    CardPosition `json:"position"`
	SearchEpoch int          `json:"searchEpoch"`
	Reason      string       `json:"reason"`
}

// TiktokShopLinksResult is the structured result payload inside RunOutput.Result.
type TiktokShopLinksResult struct {
	Keyword         string                     `json:"keyword"`
	Links           []string                   `json:"links"`
	ProductIDs      []string                   `json:"productIds"`
	NoResults       bool                       `json:"noResults"`
	Items           []TiktokShopLinkItem       `json:"items"`
	Duplicates      []string                   `json:"duplicates"`
	LiveRoomEntries int                        `json:"liveRoomEntries"`
	Unresolved      []TiktokShopUnresolvedLink `json:"unresolved"`
	SearchEpochs    int                        `json:"searchEpochs"`
	Researched      bool                       `json:"researched"`
}

// TikTokPages defines the Choice criteria for page classification.
var TikTokPages = map[string]any{
	"video_feed":     map[string]any{"what": "TikTok short-video feed: one full-screen video with Like, Comment and Share icons on the right edge and tabs such as Following, Shop and For You at the top"},
	"live_room":      map[string]any{"what": "TikTok LIVE room: a host streaming live, a viewer count, scrolling chat messages and gifts"},
	"shop_home":      map[string]any{"what": "TikTok Shop home page: a search box at the top, banners or category icons, and a feed of products, with no keyboard open"},
	"search_input":   map[string]any{"what": "Search input page: a search text field at the top with a Search button beside it, recent searches or suggestions below, usually with a keyboard"},
	"results_grid":   map[string]any{"what": "Product search results page: the search field shows the query at the top, filter tabs such as Best match below it, and a grid of product cards with prices", "not_for": "A page that says No results found"},
	"no_results":     map[string]any{"what": "Search results page that shows a \"No results found\" message instead of product cards"},
	"product_detail": map[string]any{"what": "TikTok Shop product detail page: a large product photo, the price and title, and a Buy now button at the bottom"},
	"other_app":      map[string]any{"what": "A screen of an app that is not TikTok, such as Shopee, MercadoLibre, Chrome or the Android home screen"},
	"other":          map[string]any{"what": "Any other TikTok screen"},
}

// BaseQuestions are asked on every TikTok observation.
var BaseQuestions = map[string]JevQuestion{
	"page": ChoiceQuestion(
		"Which kind of page is shown in `screen`? Judge the page itself and ignore any popup, dialog, share panel or keyboard drawn on top of it.",
		TikTokPages,
	),
	"popup": NoulQuestion(
		"Is a popup or dialog (such as a coupon offer, a promotion, a permission request or a tip) drawn on top of the page in `screen`, covering part of it?",
		map[string]any{
			"true":  map[string]any{"what": "A dialog or popup over the page that has to be closed first", "examples": []string{`a "You've got new offers!" coupon card with Claim all`, `a "Got it" tip dialog`, "an allow-notifications prompt"}},
			"false": map[string]any{"what": "No popup: the page is uncovered, or only a keyboard, a share panel or a small floating video window is shown", "examples": []string{"an on-screen keyboard", `a "Send to" share panel with Copy link`, "a small floating video player in a corner of a product page", "a plain product grid"}},
		},
	),
	"share_open":  NoulQuestion("Is a share panel titled \"Send to\", with a Copy link button, open at the bottom of `screen`?"),
	"no_results":  NoulQuestion("Does `screen` show a message saying that no results were found for the search?"),
	"popup_close": BoxQuestion("the close button (an X) of the popup or dialog in `screen`"),
	"loading": NoulQuestion(
		"Is `screen` blank or still loading: mostly empty or black, with no app content besides the status bar?",
		map[string]any{"false": map[string]any{"what": "The app shows content", "examples": []string{"a video", "a product grid", "a search page"}}},
	),
	"home_feed": NoulQuestion(
		"Is `screen` the TikTok home feed, with the Following and For You tabs at the top and the Home, Friends, +, Inbox and Profile bar at the bottom?",
		map[string]any{"false": map[string]any{"what": "Not the home feed", "examples": []string{"a single video opened from a product or a search, with a back arrow at the top-left and no Home / Inbox / Profile bar", "the TikTok Shop page", "a product page"}}},
	),
}

// NavQuestions are asked while navigating from the video feed / shop home to search.
var NavQuestions = map[string]JevQuestion{
	"shop_tab_present":    NoulQuestion("Is there a \"Shop\" tab in the top navigation bar of `screen`?"),
	"shop_tab":            BoxQuestion("the \"Shop\" tab in the top navigation bar of `screen`"),
	"shop_search_present": NoulQuestion("Is there a search box at the top of the TikTok Shop page in `screen`?"),
	"shop_search":         BoxQuestion("the search box at the top of the TikTok Shop page in `screen`"),
}

// SearchQuestions are asked on the search input / submission screens.
var SearchQuestions = map[string]JevQuestion{
	"field_has_keyword": NoulQuestion(
		"Does the search text field at the top of `screen` contain exactly the text in `keyword`?",
		map[string]any{"false": map[string]any{"what": "The field is empty, shows only grey placeholder or suggestion text, or shows different text"}},
	),
	"search_button_present": NoulQuestion("Is there a \"Search\" button next to the search field at the top of `screen`?"),
	"search_button":         BoxQuestion("the \"Search\" button next to the search field at the top of `screen`"),
}

// CardQuestions are asked on the 2x2 results grid for all four card slots.
var CardQuestions = buildCardQuestions()

func buildCardQuestions() map[string]JevQuestion {
	qs := make(map[string]JevQuestion, len(CardPositions)*5)
	for _, pos := range CardPositions {
		where := fmt.Sprintf("the %s card of the product results grid in `screen`", positionWords[pos])
		qs[string(pos)+"_price"] = NoulQuestion(fmt.Sprintf("Does %s show a price, such as \"R$ 17,99\"?", where))
		qs[string(pos)+"_sold"] = NoulQuestion(fmt.Sprintf("Does %s show how many were sold, such as \"2.4K sold\" or \"40.8K shop sales\"?", where))
		qs[string(pos)+"_live"] = NoulQuestion(
			fmt.Sprintf("Does %s have a \"LIVE\" badge on its picture, showing a live stream?", where),
			map[string]any{"false": map[string]any{"what": "No LIVE badge on the picture", "examples": []string{"a play triangle icon on a product photo", "a discount badge such as -43%", "the LIVE filter chip above the grid"}}},
		)
		qs[string(pos)+"_ad"] = NoulQuestion(fmt.Sprintf("Does %s show an \"Ad\" or \"Sponsored\" label?", where))
		qs[string(pos)+"_card"] = BoxQuestion(where)
	}
	return qs
}

// ProductQuestions are asked on the product detail page / share panel.
var ProductQuestions = map[string]JevQuestion{
	"share_icon_present": NoulQuestion("Is there a Share icon (a curved arrow) in the top bar of `screen`?"),
	"share_icon":         BoxQuestion("the Share icon (a curved arrow) in the top bar of `screen`"),
	"copy_link_present":  NoulQuestion("Is there a \"Copy link\" button in a share panel in `screen`?"),
	"copy_link":          BoxQuestion("the \"Copy link\" button in the share panel of `screen`"),
	"relevant":           NoulQuestion("Is the product shown in `screen` the kind of product that the search text in `keyword` names?"),
	"product_sheet": NoulQuestion(
		"Is the product in `screen` shown in a sheet that covers only the lower part of the screen, with a video still visible above the sheet?",
		map[string]any{"false": map[string]any{"what": "A full-screen product page whose top bar (back or close button, search box, share and cart icons) sits at the very top of the screen, or any page that is not a product page"}},
	),
	"sheet_share_icon": BoxQuestion("the Share icon (a curved arrow) at the top-right of the product sheet in `screen`"),
	"sheet_cart_icon":  BoxQuestion("the shopping cart icon at the top-right of the product sheet in `screen`"),
}

// SheetShareConfirm confirms the ringed control on a half-sheet is the Share arrow.
var SheetShareConfirm = NoulQuestion(
	"Is the control inside the red circle in `crop` a Share icon (a curved arrow pointing right)?",
	map[string]any{"false": map[string]any{"what": "Any other control or empty space", "examples": []string{"a shopping cart icon", "a three-dots menu icon", "empty space between two icons"}}},
)

// BoxRegion describes expected normalized screen position and dimensions for a control.
type BoxRegion struct {
	X         *[2]float64
	Y         *[2]float64
	MinWidth  *float64
	MaxWidth  *float64
	MinHeight *float64
	MaxHeight *float64
}

func rng(a, b float64) *[2]float64 { return &[2]float64{a, b} }
func flt(v float64) *float64       { return &v }

// TikTokBoxRegions defines expected regions on a portrait phone for geometry-assisted boxes.
var TikTokBoxRegions = map[string]BoxRegion{
	"shop_tab":          {Y: rng(0, 0.15), MaxWidth: flt(0.25)},
	"popup_close":       {MaxWidth: flt(0.15), MaxHeight: flt(0.08)},
	"shop_search":       {Y: rng(0, 0.2), MinWidth: flt(0.3)},
	"search_button":     {X: rng(0.6, 1), Y: rng(0, 0.15), MaxWidth: flt(0.3)},
	"share_icon":        {X: rng(0.5, 1), Y: rng(0, 0.15), MaxWidth: flt(0.15)},
	"sheet_share_icon":  {X: rng(0.6, 0.79), Y: rng(0.15, 0.7), MaxWidth: flt(0.12), MaxHeight: flt(0.08)},
	"sheet_cart_icon":   {X: rng(0.74, 0.9), Y: rng(0.15, 0.7), MaxWidth: flt(0.12), MaxHeight: flt(0.08)},
	"copy_link":         {X: rng(0, 0.5), Y: rng(0.6, 1), MaxWidth: flt(0.3)},
	"top_left_card":     {X: rng(0, 0.5), Y: rng(0.2, 0.75), MinWidth: flt(0.3), MaxWidth: flt(0.55), MinHeight: flt(0.15)},
	"top_right_card":    {X: rng(0.5, 1), Y: rng(0.2, 0.75), MinWidth: flt(0.3), MaxWidth: flt(0.55), MinHeight: flt(0.15)},
	"bottom_left_card":  {X: rng(0, 0.5), Y: rng(0.45, 1), MinWidth: flt(0.3), MaxWidth: flt(0.55), MinHeight: flt(0.15)},
	"bottom_right_card": {X: rng(0.5, 1), Y: rng(0.45, 1), MinWidth: flt(0.3), MaxWidth: flt(0.55), MinHeight: flt(0.15)},
}

// TikTokExpectedLabels maps labelled targets to their expected localized labels (en/pt/es).
var TikTokExpectedLabels = map[string][]string{
	"shop_tab":         {"Shop", "Loja", "Tienda"},
	"share_icon":       {"Share", "Compartilhar", "Compartir"},
	"sheet_share_icon": {"Share", "Compartilhar", "Compartir"},
	"copy_link":        {"Copy link", "Copiar link", "Copiar enlace"},
	"popup_close":      {"Close", "Fechar", "Cerrar", "Dismiss"},
}

// BoxFitsRegion reports whether box center and dimensions fit inside region.
func BoxFitsRegion(box JevBox, region BoxRegion, hasRegion bool) bool {
	if !hasRegion {
		return false
	}
	cx := (box.Left + box.Right) / 2
	cy := (box.Top + box.Bottom) / 2
	width := box.Right - box.Left
	height := box.Bottom - box.Top
	inside := func(v float64, r *[2]float64) bool {
		return r == nil || (v >= r[0] && v <= r[1])
	}
	if !inside(cx, region.X) || !inside(cy, region.Y) {
		return false
	}
	if region.MinWidth != nil && width < *region.MinWidth {
		return false
	}
	if region.MaxWidth != nil && width > *region.MaxWidth {
		return false
	}
	if region.MinHeight != nil && height < *region.MinHeight {
		return false
	}
	if region.MaxHeight != nil && height > *region.MaxHeight {
		return false
	}
	return true
}

func mergeQuestions(maps ...map[string]JevQuestion) map[string]JevQuestion {
	out := make(map[string]JevQuestion)
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

type tiktokGoal string

const (
	goalReachSearch tiktokGoal = "reach_search"
	goalType        tiktokGoal = "type"
	goalResults     tiktokGoal = "results"
	goalPick        tiktokGoal = "pick"
	goalOpenShare   tiktokGoal = "open_share"
	goalCopy        tiktokGoal = "copy"
	goalReturn      tiktokGoal = "return"
)

var goalQuestions = map[tiktokGoal]map[string]JevQuestion{
	goalReachSearch: mergeQuestions(BaseQuestions, NavQuestions),
	goalType:        mergeQuestions(BaseQuestions, SearchQuestions),
	goalResults:     mergeQuestions(BaseQuestions, SearchQuestions, CardQuestions),
	goalPick:        mergeQuestions(BaseQuestions, CardQuestions),
	goalOpenShare:   mergeQuestions(BaseQuestions, ProductQuestions),
	goalCopy:        mergeQuestions(BaseQuestions, ProductQuestions),
	goalReturn:      mergeQuestions(BaseQuestions, CardQuestions),
}

// AssertItemsResolved verifies every counted item carries a consistent productId and finalUrl.
func AssertItemsResolved(items []TiktokShopLinkItem) error {
	for _, item := range items {
		id, ok := ProductIDFromURL(item.FinalURL)
		if item.ProductID == "" || item.FinalURL == "" || !ok || id != item.ProductID {
			return fmt.Errorf("invariant violated: item %s has no resolved product (productId=%q, finalUrl=%q)", item.Link, item.ProductID, item.FinalURL)
		}
	}
	return nil
}

// AssertItemScreenshots verifies every counted item's PNG screenshot exists and matches its hash & size.
func AssertItemScreenshots(items []TiktokShopLinkItem, runDir string) error {
	verifyShot := func(itemID string, shot ProductScreenshot) error {
		if shot.File == "" || runDir == "" || shot.Step < 1 {
			return fmt.Errorf("invariant violated: item %s has invalid product screenshot metadata", itemID)
		}
		path := filepath.Join(runDir, shot.File)
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("invariant violated: product screenshot %s of item %s is missing: %w", shot.File, itemID, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != shot.SHA256 {
			return fmt.Errorf("invariant violated: product screenshot %s of item %s sha256 mismatch", shot.File, itemID)
		}
		return nil
	}
	for _, item := range items {
		if err := verifyShot(item.ProductID, item.ProductScreenshot); err != nil {
			return err
		}
		for _, extra := range item.ExtraScreenshots {
			if err := verifyShot(item.ProductID, extra); err != nil {
				return err
			}
		}
	}
	return nil
}

// RunTikTokShopLinks runs the tiktok-shop-links state machine directly on opts.Device and opts.Jev.
func RunTikTokShopLinks(ctx context.Context, opts FlowOptions, params TiktokShopLinksParams) (*RunOutput, error) {
	normParams, err := normalizeParams(params)
	if err != nil {
		return nil, err
	}
	if opts.RunDir == "" {
		dir, err := os.MkdirTemp("", "flow-playbook-tiktok-shop-links-*")
		if err != nil {
			return nil, fmt.Errorf("create temp runDir: %w", err)
		}
		opts.RunDir = dir
	}
	if opts.PlaybookID == "" {
		opts.PlaybookID = "tiktok-shop-links"
	}
	if len(opts.AllowedPackages) == 0 {
		opts.AllowedPackages = []string{TikTokPackage}
	}
	opts.Params = normParams

	rt, err := NewFlowRuntime(opts)
	if err != nil {
		return nil, err
	}
	out := rt.Run(ctx, func(ctx context.Context, rt *FlowRuntime) (bool, any, string, error) {
		return runTikTokStateMachine(ctx, rt, normParams)
	})
	return out, nil
}

type cardFrame struct {
	img  image.Image
	step int
}

type activeCard struct {
	position     CardPosition
	ad           bool
	sold         bool
	relevance    *float64
	sheet        bool
	shareFrame   *cardFrame
	productFrame *cardFrame
	extraFrames  []*cardFrame
}

type cardView struct {
	position CardPosition
	product  float64
	sold     float64
	live     float64
	ad       float64
	box      JevAnswer
}

type aimResult struct {
	point  RatioPoint
	source CoordSource
}

func runTikTokStateMachine(ctx context.Context, rt *FlowRuntime, params TiktokShopLinksParams) (bool, any, string, error) {
	T := rt.thresholds
	keyword := params.Keyword

	items := []TiktokShopLinkItem{}
	duplicates := []string{}
	unresolved := []TiktokShopUnresolvedLink{}
	liveRoomEntries := 0
	inLiveRoom := false
	liveBackTried := false
	liveRestarted := false
	liveLoadWaits := 0
	consentBackTried := false
	consentRestarts := 0
	seen := make(map[string]bool)
	searchEpoch := 0
	epochCounted := true

	buildResult := func(noResults bool) (*TiktokShopLinksResult, error) {
		if err := AssertItemsResolved(items); err != nil {
			return nil, err
		}
		if err := AssertItemScreenshots(items, rt.runDir); err != nil {
			return nil, err
		}
		links := make([]string, len(items))
		productIDs := make([]string, len(items))
		for i, item := range items {
			links[i] = item.Link
			productIDs[i] = item.ProductID
		}
		return &TiktokShopLinksResult{
			Keyword:         keyword,
			Links:           links,
			ProductIDs:      productIDs,
			NoResults:       noResults,
			Items:           append([]TiktokShopLinkItem{}, items...),
			Duplicates:      append([]string{}, duplicates...),
			LiveRoomEntries: liveRoomEntries,
			Unresolved:      append([]TiktokShopUnresolvedLink{}, unresolved...),
			SearchEpochs:    searchEpoch,
			Researched:      searchEpoch > 1,
		}, nil
	}

	updatePartial := func() error {
		res, err := buildResult(false)
		if err != nil {
			return err
		}
		rt.partial = res
		return nil
	}
	if err := updatePartial(); err != nil {
		return false, nil, "", err
	}

	pageOf := func(a map[string]JevAnswer) string {
		ans := a["page"]
		if ans.Confidence != nil && *ans.Confidence >= T.Page {
			return ans.Choice
		}
		return "uncertain"
	}
	yes := func(a JevAnswer) bool {
		return a.Noul >= T.Popup
	}
	located := func(present *JevAnswer, box JevAnswer, name string, quiet bool) bool {
		if present != nil && present.Noul < T.Present {
			return false
		}
		conf := 0.0
		if box.Confidence != nil {
			conf = *box.Confidence
		}
		if conf >= T.Box {
			return true
		}
		region, ok := TikTokBoxRegions[name]
		if conf >= T.BoxGeometry && box.Box != nil && BoxFitsRegion(*box.Box, region, ok) {
			if !quiet {
				rt.Decide(fmt.Sprintf("%s box %.2f accepted by its expected region", name, conf))
			}
			return true
		}
		return false
	}

	aim := func(obs *Observation, name string, box *JevAnswer) *aimResult {
		expected := TikTokExpectedLabels[name]
		reg := TikTokBoxRegions[name]
		centerReg := CenterRegion{X: reg.X, Y: reg.Y}
		if name == "popup_close" {
			if box == nil || box.Box == nil {
				return nil
			}
			c := JevBoxCenter(*box.Box)
			centerReg = CenterRegion{
				X: rng(c.X-popupCloseTreeRadius, c.X+popupCloseTreeRadius),
				Y: rng(c.Y-popupCloseTreeRadius, c.Y+popupCloseTreeRadius),
			}
		}
		lookup := FindTreeTarget(obs.Tree, expected, centerReg)
		if lookup.Found != nil {
			rt.Decide(fmt.Sprintf("%s from the UI tree (%q)", name, lookup.Found.Label))
			return &aimResult{point: lookup.Found.Point, source: CoordTree}
		}
		if lookup.Candidates > 1 {
			rt.Decide(fmt.Sprintf("%s: %s in the UI tree; using the Jev box", name, lookup.Reason))
		}
		if box != nil && box.Box != nil {
			return &aimResult{point: JevBoxCenter(*box.Box), source: CoordJevBox}
		}
		return nil
	}

	isHome := func(obs *Observation, a map[string]JevAnswer, page string) bool {
		if page == "shop_home" {
			return false
		}
		act := ""
		if obs.App != nil {
			act = obs.App.Activity
		}
		if detailActivityRe.MatchString(act) || strings.Contains(act, ".ecommerce.") {
			return false
		}
		if homeActivityRe.MatchString(act) {
			return page == "video_feed" || (page == "uncertain" && a["home_feed"].Noul >= 0.5)
		}
		return (page == "video_feed" || page == "uncertain") && a["home_feed"].Noul >= T.Popup
	}

	isSheet := func(obs *Observation, a map[string]JevAnswer, page string) bool {
		ps, ok := a["product_sheet"]
		if page != "product_detail" || !ok {
			return false
		}
		if ps.Noul >= T.Popup {
			return true
		}
		shareAns := a["sheet_share_icon"]
		shareConf := 0.0
		if shareAns.Confidence != nil {
			shareConf = *shareAns.Confidence
		}
		reg, hasReg := TikTokBoxRegions["sheet_share_icon"]
		iconsOnSheet := shareConf >= 0.6 && shareAns.Box != nil && BoxFitsRegion(*shareAns.Box, reg, hasReg)
		var treeHasSheetShare bool
		if obs != nil && obs.Tree != nil {
			treeHasSheetShare = FindTreeTarget(obs.Tree, TikTokExpectedLabels["sheet_share_icon"], CenterRegion{X: rng(0.55, 1), Y: rng(0.15, 0.70)}).Candidates > 0
		}
		return ps.Noul >= 0.25 && (iconsOnSheet || treeHasSheetShare)
	}

	back := func(obs *Observation, a map[string]JevAnswer, reason string) (bool, error) {
		if isHome(obs, a, pageOf(a)) {
			rt.Decide(fmt.Sprintf("BACK refused on the home feed (%s)", reason))
			return false, nil
		}
		observedHome := obs.App != nil && homeActivityRe.MatchString(obs.App.Activity)
		return rt.Key(ctx, driver.KeyBack, reason, func(app *ForegroundApp) string {
			if !observedHome && homeActivityRe.MatchString(app.Activity) {
				parts := strings.Split(app.Activity, ".")
				return fmt.Sprintf("the screen changed to %s (home)", parts[len(parts)-1])
			}
			return ""
		})
	}

	sheetShareCandidates := func(obs *Observation, a map[string]JevAnswer) []aimResult {
		usable := func(box JevAnswer, name string) bool {
			conf := 0.0
			if box.Confidence != nil {
				conf = *box.Confidence
			}
			reg, hasReg := TikTokBoxRegions[name]
			return conf >= T.BoxGeometry && box.Box != nil && BoxFitsRegion(*box.Box, reg, hasReg)
		}
		var cart *RatioPoint
		if usable(a["sheet_cart_icon"], "sheet_cart_icon") {
			c := JevBoxCenter(*a["sheet_cart_icon"].Box)
			cart = &c
		}
		var points []aimResult
		if usable(a["sheet_share_icon"], "sheet_share_icon") {
			share := JevBoxCenter(*a["sheet_share_icon"].Box)
			if cart == nil || cart.X-share.X >= SheetIconSpacing/2 {
				points = append(points, aimResult{point: share, source: CoordJevBox})
			}
		}
		if cart != nil {
			points = append(points, aimResult{
				point:  RatioPoint{X: cart.X - SheetIconSpacing, Y: cart.Y},
				source: CoordDerived,
			})
		}

		var dedup []aimResult
		for _, cand := range points {
			dup := false
			for _, other := range dedup {
				if math.Abs(other.point.X-cand.point.X) < 0.015 && math.Abs(other.point.Y-cand.point.Y) < 0.015 {
					dup = true
					break
				}
			}
			if !dup {
				dedup = append(dedup, cand)
			}
		}
		// Sort leftmost first.
		for i := 0; i < len(dedup); i++ {
			for j := i + 1; j < len(dedup); j++ {
				if dedup[j].point.X < dedup[i].point.X {
					dedup[i], dedup[j] = dedup[j], dedup[i]
				}
			}
		}

		reg := TikTokBoxRegions["sheet_share_icon"]
		lookup := FindTreeTarget(obs.Tree, TikTokExpectedLabels["sheet_share_icon"], CenterRegion{X: reg.X, Y: reg.Y})
		if lookup.Found != nil {
			rt.Decide(fmt.Sprintf("sheet_share_icon from the UI tree (%q)", lookup.Found.Label))
			treePt := lookup.Found.Point
			out := []aimResult{{point: treePt, source: CoordTree}}
			for _, other := range dedup {
				if math.Abs(other.point.X-treePt.X) >= 0.015 || math.Abs(other.point.Y-treePt.Y) >= 0.015 {
					out = append(out, other)
				}
			}
			return out
		}
		return dedup
	}

	var (
		shareTaps         int
		shareWaits        int
		skippedCards      int
		goal              = goalReachSearch
		misses            int
		actions           int
		typed             int
		popupCloses       int
		pageQualified     = make(map[CardPosition]bool)
		liveMarked        = make(map[CardPosition]bool)
		opened                = make(map[CardPosition]bool)
		scrolls               int
		scrollsWithoutNewItem int
		scrollsWithoutLocate  int
		itemsAtLastScroll     int
		backs                 int
		gridWaits         int
		card              *activeCard
		cardJustTapped    bool
		lastRelaunches    = rt.relaunches
		pendingRelocate   bool
		loadingWaits      int
		uncertainWaits    int
		uncertainBacks    int
		uncertainRestarts int
		videoBacks        int
		takenLink         string
	)

	isKnownActivePage := func(p string) bool {
		switch p {
		case "results_grid", "product_detail", "search_input", "shop_home", "video_feed", "live_room":
			return true
		default:
			return false
		}
	}

	newPage := func() {
		pageQualified = make(map[CardPosition]bool)
		opened = make(map[CardPosition]bool)
		liveMarked = make(map[CardPosition]bool)
	}
	resetScrolls := func() {
		scrolls = 0
		scrollsWithoutNewItem = 0
		scrollsWithoutLocate = 0
		itemsAtLastScroll = len(items)
	}
	setGoal := func(next tiktokGoal) {
		if next != goal {
			misses = 0
			actions = 0
			backs = 0
		}
		goal = next
	}
	miss := func(why, intent string) error {
		misses++
		rt.Decide(fmt.Sprintf("miss %d: %s", misses, why))
		if misses >= 2 {
			misses = 0
			_, link, err := rt.Takeover(ctx, intent, why)
			if err != nil {
				return err
			}
			if link != "" {
				takenLink = link
			}
		}
		return nil
	}

	// failCardShareOrCopy isolates single-card Share/Copy failures: after local retries
	// on the card are exhausted (exhaustedAlready, e.g. shareTaps >= 3, or a prior miss
	// already retried on this card), skip back to results_grid up to MaxSkippedCards times
	// before falling back to miss()/Takeover.
	failCardShareOrCopy := func(obs *Observation, a map[string]JevAnswer, exhaustedAlready bool, why, intent string) (bool, error) {
		if skippedCards < MaxSkippedCards && len(items) < params.Count && (exhaustedAlready || misses >= 1) {
			skippedCards++
			pos := CardPosition("current")
			if card != nil {
				pos = card.position
			}
			rt.Decide(fmt.Sprintf("skipping %s card (%d/%d) without usable share/copy: %s", pos, skippedCards, MaxSkippedCards, why))
			card = nil
			shareTaps = 0
			shareWaits = 0
			setGoal(goalReturn)
			if _, err := back(obs, a, "skip card without usable share/copy"); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := miss(why, intent); err != nil {
			return false, err
		}
		return false, nil
	}

	takeClipboard := func(before string) (string, error) {
		val, err := rt.WaitClipboardChange(ctx, before)
		if err != nil {
			return "", err
		}
		if val == before {
			return "", nil
		}
		link, ok := ExtractTikTokURL(val)
		if !ok {
			return "", nil
		}
		return link, nil
	}

	storeResolved := func(link string, res *LinkResolution, targetCard *activeCard, epoch int) (bool, error) {
		var productURL string
		var failure string
		if id, ok := ProductIDFromURL(link); ok {
			productURL = link
			_ = id
		} else if res != nil {
			if res.Matched {
				if _, ok := ProductIDFromURL(res.URL); ok {
					productURL = res.URL
				}
			}
			if productURL == "" {
				failure = RedactSensitiveText(res.Reason)
				if failure == "" {
					failure = "no product URL"
				}
			}
		}

		productID, hasID := ProductIDFromURL(productURL)
		var frame *cardFrame
		if targetCard != nil {
			if targetCard.shareFrame != nil {
				frame = targetCard.shareFrame
			} else {
				frame = targetCard.productFrame
			}
		}
		pos := CardTopLeft
		if targetCard != nil {
			pos = targetCard.position
		}
		if epoch < 1 {
			epoch = 1
		}

		switch {
		case productURL != "" && hasID && !seen[productID] && frame == nil:
			unresolved = append(unresolved, TiktokShopUnresolvedLink{
				Link:        RedactURL(link),
				Position:    pos,
				SearchEpoch: epoch,
				Reason:      "no product-page frame was observed for this card",
			})
			rt.Decide(fmt.Sprintf("link for %s has no product-page screenshot; not counted, next card", productID))
		case productURL == "" || !hasID:
			if failure == "" {
				failure = "no product ID in the link"
			}
			unresolved = append(unresolved, TiktokShopUnresolvedLink{
				Link:        RedactURL(link),
				Position:    pos,
				SearchEpoch: epoch,
				Reason:      RedactSensitiveText(failure),
			})
			rt.Decide(fmt.Sprintf("link %s did not resolve to a product ID (%s); not counted, next card", RedactURL(link), RedactSensitiveText(failure)))
		case seen[productID]:
			duplicates = append(duplicates, productID)
			rt.Decide(fmt.Sprintf("duplicate product %s; not counted", productID))
		default:
			seen[productID] = true
			itemIndex := len(items) + 1
			shot, err := rt.SaveProductFrame(itemIndex, frame.step, frame.img)
			if err != nil {
				return false, err
			}
			var extraShots []ProductScreenshot
			if targetCard != nil && len(targetCard.extraFrames) > 0 && rt.runDir != "" {
				for idx, ef := range targetCard.extraFrames {
					if ef == nil || ef.img == nil {
						continue
					}
					data, hash, w, h, encErr := EncodePNG(ef.img)
					if encErr != nil {
						rt.Decide(fmt.Sprintf("gallery photo %d encode failed (ignored): %v", idx+1, encErr))
						continue
					}
					fileName := fmt.Sprintf("product-%02d-gallery-%d.png", itemIndex, len(extraShots)+1)
					if wErr := writeSecretFile(filepath.Join(rt.runDir, fileName), data); wErr != nil {
						rt.Decide(fmt.Sprintf("gallery photo %d write failed (ignored): %v", idx+1, wErr))
						continue
					}
					stepIdx := ef.step
					if stepIdx < 1 {
						stepIdx = frame.step
					}
					extraShots = append(extraShots, ProductScreenshot{
						File:   fileName,
						SHA256: hash,
						Width:  w,
						Height: h,
						Step:   stepIdx,
					})
				}
			}
			var rel *float64
			if targetCard != nil && targetCard.relevance != nil {
				v := math.Round(*targetCard.relevance*1000) / 1000
				rel = &v
			}
			items = append(items, TiktokShopLinkItem{
				Link:              link,
				ProductID:         productID,
				FinalURL:          CanonicalProductURL(productID),
				Position:          pos,
				Ad:                targetCard != nil && targetCard.ad,
				Sold:              targetCard != nil && targetCard.sold,
				Relevance:         rel,
				SearchEpoch:       epoch,
				Sheet:             targetCard != nil && targetCard.sheet,
				ProductScreenshot: shot,
				ExtraScreenshots:  extraShots,
			})
			rt.Decide(fmt.Sprintf("stored link %d/%d: %s", len(items), params.Count, productID))
		}
		if err := updatePartial(); err != nil {
			return false, err
		}
		return len(items) >= params.Count, nil
	}

	store := func(link string) (bool, error) {
		var res *LinkResolution
		if _, ok := ProductIDFromURL(link); !ok {
			r := rt.ResolveLink(ctx, link)
			res = &r
		}
		done, err := storeResolved(link, res, card, searchEpoch)
		card = nil
		return done, err
	}

	captureGalleryFrames := func(obs *Observation, targetCard *activeCard) {
		if targetCard == nil || obs == nil || obs.Step == nil {
			return
		}
		if rt.lastConsent != nil && rt.lastConsent.Present {
			return
		}
		var baseImg image.Image
		if targetCard.productFrame != nil {
			baseImg = targetCard.productFrame.img
		} else if targetCard.shareFrame != nil {
			baseImg = targetCard.shareFrame.img
		}
		seenHashes := make(map[string]bool, 3)
		if h := galleryCropHash(baseImg, targetCard.sheet); h != "" {
			seenHashes[h] = true
		}
		y := 0.30
		if targetCard.sheet {
			y = 0.48
		}
		w, h := obs.Screen.SourceWidth, obs.Screen.SourceHeight
		if obs.Tree != nil && obs.Tree.Width > 0 && obs.Tree.Height > 0 {
			w, h = obs.Tree.Width, obs.Tree.Height
		}
		from := RatioPoint{X: 0.80, Y: y}
		to := RatioPoint{X: 0.20, Y: y}
		pFrom := screen.Point{X: int(math.Round(from.X * float64(w))), Y: int(math.Round(from.Y * float64(h)))}
		pTo := screen.Point{X: int(math.Round(to.X * float64(w))), Y: int(math.Round(to.Y * float64(h)))}
		settle := 350 * time.Millisecond
		if rt.settleDelay > 0 && rt.settleDelay < settle {
			settle = rt.settleDelay
		}
		for i := 0; i < 2; i++ {
			rt.addAction(map[string]any{
				"type":       "swipe",
				"from":       from,
				"to":         to,
				"durationMs": int64(220),
				"reason":     fmt.Sprintf("gallery photo %d", i+1),
			})
			if sErr := rt.device.Swipe(ctx, pFrom, pTo, 220*time.Millisecond); sErr != nil {
				rt.Decide(fmt.Sprintf("gallery swipe %d failed (ignored): %v", i+1, sErr))
				break
			}
			if slErr := rt.Sleep(ctx, settle); slErr != nil {
				rt.Decide(fmt.Sprintf("gallery settle %d interrupted (ignored): %v", i+1, slErr))
				break
			}
			img, shotErr := rt.device.Screenshot(ctx)
			if shotErr != nil {
				rt.Decide(fmt.Sprintf("gallery screenshot %d failed (ignored): %v", i+1, shotErr))
				break
			}
			if img == nil || IsBlackImage(img) {
				rt.Decide(fmt.Sprintf("gallery screenshot %d empty/black; stop early", i+1))
				break
			}
			hash := galleryCropHash(img, targetCard.sheet)
			if hash == "" || seenHashes[hash] {
				rt.Decide(fmt.Sprintf("gallery photo %d unchanged; stop early", i+1))
				break
			}
			seenHashes[hash] = true
			targetCard.extraFrames = append(targetCard.extraFrames, &cardFrame{img: img, step: obs.Step.Index})
		}
	}

	type pendingLinkResolve struct {
		link  string
		card  *activeCard
		epoch int
		ch    chan LinkResolution
	}
	var pendingResolve *pendingLinkResolve

	flushPendingResolve := func(record bool) (bool, error) {
		if pendingResolve == nil {
			return false, nil
		}
		p := pendingResolve
		pendingResolve = nil
		var res LinkResolution
		select {
		case res = <-p.ch:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		if record {
			rt.recordLinkResolution(p.link, res)
		}
		return storeResolved(p.link, &res, p.card, p.epoch)
	}

	typeKeyword := func() error {
		typed++
		epochCounted = false
		return rt.InputText(ctx, keyword)
	}

	relocate := func(page string, home, shareOpen bool) (tiktokGoal, bool, bool) {
		searching := goal == goalReachSearch || goal == goalType || goal == goalResults
		if home || page == "shop_home" {
			newPage()
			resetScrolls()
			typed = 0
			card = nil
			videoBacks = 0
			return goalReachSearch, true, false
		}
		if page == "search_input" {
			typed = 0
			return goalType, true, false
		}
		if searching {
			if page == "uncertain" || page == "other" {
				return "", false, true
			}
			return "", false, false
		}
		if page == "video_feed" || page == "live_room" {
			return goalReturn, true, false
		}
		if page == "results_grid" {
			if goal == goalReturn {
				return goalReturn, true, false
			}
			return goalPick, true, false
		}
		if page == "product_detail" || shareOpen {
			if card == nil {
				return goalReturn, true, false
			}
			if goal == goalCopy {
				return goalCopy, true, false
			}
			return goalOpenShare, true, false
		}
		if page == "uncertain" || page == "other" {
			return "", false, true
		}
		return "", false, false
	}

	pick := func(obs *Observation, a map[string]JevAnswer) (bool, error) {
		cards := make([]cardView, 0, len(CardPositions))
		for _, pos := range CardPositions {
			p := string(pos)
			cards = append(cards, cardView{
				position: pos,
				product:  a[p+"_price"].Noul,
				sold:     a[p+"_sold"].Noul,
				live:     a[p+"_live"].Noul,
				ad:       a[p+"_ad"].Noul,
				box:      a[p+"_card"],
			})
		}
		mirrored := make(map[CardPosition]bool)
		for _, pair := range [][2]int{{1, 0}, {3, 2}} {
			rIdx, lIdx := pair[0], pair[1]
			view := &cards[rIdx]
			partner := cards[lIdx]
			if (view.product < 0.5 && !pageQualified[view.position]) ||
				located(nil, view.box, string(view.position)+"_card", true) ||
				!located(nil, partner.box, string(partner.position)+"_card", true) ||
				partner.box.Box == nil {
				continue
			}
			pb := *partner.box.Box
			view.box = JevAnswer{
				Type: "box",
				Box: &JevBox{
					Top:    pb.Top,
					Bottom: pb.Bottom,
					Left:   1 - pb.Right,
					Right:  1 - pb.Left,
				},
				Confidence: partner.box.Confidence,
			}
			mirrored[view.position] = true
			rt.Decide(fmt.Sprintf("%s box mirrored from %s", view.position, partner.position))
		}

		for _, view := range cards {
			if view.product >= 0.5 && view.live < 0.5 && (!params.SkipAds || view.ad < 0.5) {
				pageQualified[view.position] = true
			}
		}

		var qualified []cardView
		var qualifiedNames []string
		var skipped []string
		for _, view := range cards {
			if pageQualified[view.position] && view.live < 0.5 && !liveMarked[view.position] {
				qualified = append(qualified, view)
				qualifiedNames = append(qualifiedNames, string(view.position))
			} else if view.product >= 0.5 {
				why := "ad"
				if view.live >= 0.5 {
					why = "LIVE"
				} else if liveMarked[view.position] {
					why = "opened a LIVE room"
				}
				skipped = append(skipped, fmt.Sprintf("%s(%s)", view.position, why))
			}
		}
		var openedNames []string
		for _, pos := range CardPositions {
			if opened[pos] {
				openedNames = append(openedNames, string(pos))
			}
		}
		qualStr := "none"
		if len(qualifiedNames) > 0 {
			qualStr = strings.Join(qualifiedNames, ", ")
		}
		openStr := "none"
		if len(openedNames) > 0 {
			openStr = strings.Join(openedNames, ", ")
		}
		skipStr := ""
		if len(skipped) > 0 {
			skipStr = "; skipped " + strings.Join(skipped, ", ")
		}
		rt.Decide(fmt.Sprintf("cards: %s qualify%s; opened %s", qualStr, skipStr, openStr))

		var chosen *cardView
		var firstUnlocated *cardView
		for i := range qualified {
			q := &qualified[i]
			if opened[q.position] {
				continue
			}
			if located(nil, q.box, string(q.position)+"_card", false) && q.box.Box != nil {
				chosen = q
				break
			}
			if firstUnlocated == nil {
				firstUnlocated = q
			}
		}
		if chosen != nil {
			opened[chosen.position] = true
			scrollsWithoutLocate = 0
			card = &activeCard{
				position: chosen.position,
				ad:       chosen.ad >= 0.5,
				sold:     chosen.sold >= 0.5,
			}
			shareTaps = 0
			shareWaits = 0
			setGoal(goalOpenShare)
			src := CoordJevBox
			if mirrored[chosen.position] {
				src = CoordJevBoxMirrored
			}
			// Give PDP hydration enough settle time before the first Share tap.
			tapped, err := rt.Tap(ctx, obs, JevBoxCenter(*chosen.box.Box), string(chosen.position)+" card", TapOptions{
				SettleDelay: max(rt.settleDelay, 1750*time.Millisecond),
				CoordSource: src,
			})
			if err != nil {
				return false, err
			}
			if tapped {
				cardJustTapped = true
			} else {
				card = nil
				setGoal(goalPick)
			}
			return false, nil
		}
		scrollingUnlocated := false
		if firstUnlocated != nil {
			card = nil
			setGoal(goalPick)
			if (len(opened) > 0 || scrollsWithoutLocate < 2) && scrolls < params.MaxScrolls {
				if len(opened) == 0 {
					scrollingUnlocated = true
					rt.Decide(fmt.Sprintf("no qualified card located yet (%s); bounded scroll (%d/2)", firstUnlocated.position, scrollsWithoutLocate+1))
				} else {
					rt.Decide("remaining qualified cards have no usable box; scrolling")
				}
			} else {
				conf := 0.0
				if firstUnlocated.box.Confidence != nil {
					conf = *firstUnlocated.box.Confidence
				}
				return false, miss(
					fmt.Sprintf("%s card box confidence %.2f is below %.2f", firstUnlocated.position, conf, T.Box),
					fmt.Sprintf("Open the product card in the %s position of the TikTok Shop results grid by tapping its photo. Stop when its product page shows.", positionWords[firstUnlocated.position]),
				)
			}
		}

		anyProduct := false
		for _, view := range cards {
			if view.product >= 0.5 {
				anyProduct = true
				break
			}
		}
		if !anyProduct && gridWaits < 2 {
			gridWaits++
			rt.Decide("no product cards visible yet; wait for the grid")
			return false, rt.Sleep(ctx, min(rt.coldStartDelay, 1200*time.Millisecond))
		}
		gridWaits = 0
		if scrolls > 0 {
			if len(items) > itemsAtLastScroll {
				scrollsWithoutNewItem = 0
			} else {
				scrollsWithoutNewItem++
			}
		}
		if scrollsWithoutNewItem >= 2 && len(items) > 0 {
			rt.Decide(fmt.Sprintf("no new unique items after %d consecutive scrolls; stopping cleanly with %d links", scrollsWithoutNewItem, len(items)))
			return true, nil
		}
		if scrolls >= params.MaxScrolls {
			reason := fmt.Sprintf("no product cards found after %d scrolls", scrolls)
			if len(items) > 0 {
				reason = fmt.Sprintf("only %d of %d links after %d scrolls", len(items), params.Count, scrolls)
			}
			return false, &flowStopError{status: StatusFailed, reason: reason}
		}
		itemsAtLastScroll = len(items)
		distance := 0.45
		if cards[2].product >= 0.5 && located(nil, cards[2].box, "bottom_left_card", true) && cards[2].box.Box != nil {
			distance = math.Min(0.7, math.Max(0.25, cards[2].box.Box.Top-0.22))
		}
		scrolls++
		if scrollingUnlocated {
			scrollsWithoutLocate++
		}
		newPage()
		_, err := rt.Swipe(ctx, obs, RatioPoint{X: 0.5, Y: 0.85}, RatioPoint{X: 0.5, Y: 0.85 - distance}, 900*time.Millisecond, fmt.Sprintf("scroll %d", scrolls))
		return false, err
	}

	runPick := func(obs *Observation, a map[string]JevAnswer) (bool, *TiktokShopLinksResult, error) {
		done, err := pick(obs, a)
		if err != nil || !done {
			return false, nil, err
		}
		res, bErr := buildResult(false)
		if bErr != nil {
			return false, nil, bErr
		}
		return true, res, nil
	}

	for {
		obs, err := rt.Observe(ctx, string(goal), goalQuestions[goal], map[string]any{"keyword": keyword})
		if err != nil {
			if pendingResolve != nil && ctx.Err() == nil {
				_, _ = flushPendingResolve(false)
			}
			return false, nil, "", err
		}
		if pendingResolve != nil {
			done, fErr := flushPendingResolve(true)
			if fErr != nil {
				return false, nil, "", fErr
			}
			if done {
				res, bErr := buildResult(false)
				if bErr != nil {
					return false, nil, "", bErr
				}
				return true, res, fmt.Sprintf("collected %d links", len(items)), nil
			}
		}
		a := obs.Answers
		page := pageOf(a)
		shareOpen := yes(a["share_open"])
		tappedCard := cardJustTapped
		cardJustTapped = false
		relaunched := rt.relaunches != lastRelaunches
		lastRelaunches = rt.relaunches
		if relaunched {
			pendingRelocate = true
		}
		home := isHome(obs, a, page)

		if takenLink != "" {
			link := takenLink
			takenLink = ""
			done, err := store(link)
			if err != nil {
				return false, nil, "", err
			}
			if done {
				res, err := buildResult(false)
				if err != nil {
					return false, nil, "", err
				}
				return true, res, fmt.Sprintf("collected %d links", len(items)), nil
			}
			setGoal(goalReturn)
		}

		if yes(a["no_results"]) || page == "no_results" {
			if !epochCounted {
				searchEpoch++
				epochCounted = true
			}
			rt.Decide("search returned no results")
			res, err := buildResult(true)
			if err != nil {
				return false, nil, "", err
			}
			return true, res, "no results for the keyword", nil
		}

		inLive := page == "live_room" || (obs.App != nil && liveActivityRe.MatchString(obs.App.Activity))
		if inLive && !inLiveRoom {
			inLiveRoom = true
			liveBackTried = false
			liveRestarted = false
			liveLoadWaits = 0
			liveRoomEntries++
			if tappedCard && card != nil {
				liveMarked[card.position] = true
				rt.Decide(fmt.Sprintf("the %s card opened a LIVE room: marked LIVE for this search", card.position))
			}
			card = nil
			rt.Decide(fmt.Sprintf("in a LIVE room (%d of %d tolerated); nothing here is touched", liveRoomEntries, MaxLiveRoomEntries))
			if err := updatePartial(); err != nil {
				return false, nil, "", err
			}
			if liveRoomEntries > MaxLiveRoomEntries {
				return false, rt.partial, fmt.Sprintf("entered a LIVE room %d times (cards whose LIVE badge was not recognised); stopped instead of retrying", liveRoomEntries), nil
			}
		}
		if !inLive {
			inLiveRoom = false
		}

		if obs.Consent.Present {
			rt.Decide(fmt.Sprintf("terms / policy / consent notice on screen (%s): not touched", DescribeConsent(obs.Consent)))
			if consentRestarts >= 1 {
				rt.StopForConsent(obs)
				shotNote := ""
				if obs.Step != nil && obs.Step.Screenshot != "" {
					shotNote = fmt.Sprintf(" (frame %s)", obs.Step.Screenshot)
				}
				return false, rt.partial, fmt.Sprintf("%s: a terms / policy / consent notice is still on screen after BACK and a relaunch (%s); a person has to handle it%s", ConsentNeedsHuman, DescribeConsent(obs.Consent), shotNote), nil
			}
			if !consentBackTried {
				consentBackTried = true
				ok, bErr := back(obs, a, "leave the consent notice without confirming it")
				if bErr != nil {
					return false, nil, "", bErr
				}
				if ok {
					continue
				}
			}
			consentRestarts++
			consentBackTried = false
			if rErr := rt.RestartApp(ctx, "consent notice still on screen after BACK"); rErr != nil {
				return false, nil, "", rErr
			}
			continue
		}
		consentBackTried = false

		if isKnownActivePage(page) || inLive {
			uncertainWaits = 0
			uncertainBacks = 0
		}

		if inLive {
			if !liveBackTried && a["loading"].Noul >= T.Popup && liveLoadWaits < 2 {
				liveLoadWaits++
				rt.Decide(fmt.Sprintf("LIVE room still loading (%.2f); wait before BACK", a["loading"].Noul))
				if err := rt.Sleep(ctx, rt.coldStartDelay); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if !liveBackTried {
				liveBackTried = true
				ok, bErr := back(obs, a, "leave the LIVE room")
				if bErr != nil {
					return false, nil, "", bErr
				}
				if ok {
					continue
				}
			}
			if liveRestarted {
				return false, rt.partial, "still in a LIVE room after BACK and a relaunch", nil
			}
			liveRestarted = true
			liveBackTried = false
			if rErr := rt.RestartApp(ctx, "still in the LIVE room after BACK"); rErr != nil {
				return false, nil, "", rErr
			}
			continue
		}

		if yes(a["popup"]) && !shareOpen {
			popupCloses++
			if popupCloses > 3 {
				popupCloses = 0
				if err := miss("popup did not close", "A popup or dialog covers the TikTok screen. Close it with its close (X) button or the back key; never tap its action button (Claim, Buy, Follow, etc.). "+consentSentence); err != nil {
					return false, nil, "", err
				}
				continue
			}
			popupAns := a["popup_close"]
			popupConf := 0.0
			if popupAns.Confidence != nil {
				popupConf = *popupAns.Confidence
			}
			reg, hasReg := TikTokBoxRegions["popup_close"]
			if popupConf >= T.Box && popupAns.Box != nil && BoxFitsRegion(*popupAns.Box, reg, hasReg) {
				rt.Decide("close popup with its X")
				if target := aim(obs, "popup_close", &popupAns); target != nil {
					tapped, tErr := rt.Tap(ctx, obs, target.point, "popup close X", TapOptions{
						CoordSource:  target.source,
						ExpectLabels: TikTokExpectedLabels["popup_close"],
					})
					if tErr != nil {
						return false, nil, "", tErr
					}
					if tapped {
						continue
					}
				}
			}
			rt.Decide("close popup with BACK")
			ok, bErr := back(obs, a, "close popup")
			if bErr != nil {
				return false, nil, "", bErr
			}
			if !ok {
				if err := miss("popup on the home feed has no usable close button", "A popup or dialog covers the TikTok home screen. Close it with its close (X) button; never tap its action button (Claim, Buy, Follow, etc.) and do not press back. "+consentSentence); err != nil {
					return false, nil, "", err
				}
			}
			continue
		}

		if (page == "uncertain" || page == "other") && a["loading"].Noul >= T.Popup && loadingWaits < 4 {
			loadingWaits++
			rt.Decide(fmt.Sprintf("screen is blank / still loading (%.2f); wait", a["loading"].Noul))
			if err := rt.Sleep(ctx, rt.coldStartDelay); err != nil {
				return false, nil, "", err
			}
			continue
		}
		if a["loading"].Noul < 0.5 {
			loadingWaits = 0
		}

		if (page == "uncertain" || page == "other") && !shareOpen {
			if uncertainWaits < 2 {
				uncertainWaits++
				rt.Decide(fmt.Sprintf("screen is %s; wait for it to settle (%d/2)", page, uncertainWaits))
				if err := rt.Sleep(ctx, rt.coldStartDelay); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if uncertainBacks < 2 {
				uncertainBacks++
				rt.Decide(fmt.Sprintf("screen is still %s; press BACK (%d/2)", page, uncertainBacks))
				ok, bErr := back(obs, a, "recover from "+page+" screen")
				if bErr != nil {
					return false, nil, "", bErr
				}
				if ok {
					continue
				}
				uncertainBacks = 2
			}
			if uncertainRestarts < 2 {
				uncertainRestarts++
				uncertainWaits = 0
				uncertainBacks = 0
				loadingWaits = 0
				card = nil
				cardJustTapped = false
				shareTaps = 0
				shareWaits = 0
				backs = 0
				videoBacks = 0
				rt.Decide(fmt.Sprintf("screen is persistently %s; restart app (%d/2)", page, uncertainRestarts))
				if rErr := rt.RestartApp(ctx, "recover from persistent uncertain screen"); rErr != nil {
					return false, nil, "", rErr
				}
				continue
			}
		}

		if pendingRelocate || (home && goal != goalReachSearch) {
			wasRelocating := pendingRelocate
			next, hasNext, wait := relocate(page, home, shareOpen)
			if !wait {
				pendingRelocate = false
			}
			if hasNext {
				prefix := "on the home feed"
				if wasRelocating {
					prefix = "TikTok was relaunched"
				}
				rt.Decide(fmt.Sprintf("%s: re-locate to %s (page %s)", prefix, next, page))
				if next != goal {
					setGoal(next)
					continue
				}
			}
		}

		switch goal {
		case goalReachSearch:
			if page == "search_input" {
				setGoal(goalType)
				if err := typeKeyword(); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if shareOpen || page == "results_grid" || page == "product_detail" {
				backs++
				if backs > 4 {
					backs = 0
					if uncertainRestarts < 2 {
						uncertainRestarts++
						uncertainWaits = 0
						uncertainBacks = 0
						loadingWaits = 0
						card = nil
						cardJustTapped = false
						rt.Decide(fmt.Sprintf("stuck leaving %s at startup; restart app (%d/2)", page, uncertainRestarts))
						if rErr := rt.RestartApp(ctx, "recover from stuck startup screen"); rErr != nil {
							return false, nil, "", rErr
						}
						continue
					}
					if err := miss(fmt.Sprintf("could not leave %s at startup", page), "Open the TikTok Shop search input page: from the video feed tap the Shop tab at the top, then tap the search box at the top of the Shop page."); err != nil {
						return false, nil, "", err
					}
					continue
				}
				reason := "leave " + page
				if shareOpen {
					reason = "close share panel"
				}
				ok, bErr := back(obs, a, reason)
				if bErr != nil {
					return false, nil, "", bErr
				}
				if !ok {
					backs = 4
				}
				continue
			}
			actions++
			if actions > 4 {
				actions = 0
				if err := miss("search page not reached", "Open the TikTok Shop search input page: tap the Shop tab at the top of the video feed, then the search box at the top of the Shop page. Stop when the search text field (usually with a keyboard) is showing."); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if page == "video_feed" {
				backs = 0
				pAns := a["shop_tab_present"]
				bAns := a["shop_tab"]
				var boxPtr *JevAnswer
				if located(&pAns, bAns, "shop_tab", false) {
					boxPtr = &bAns
				}
				if target := aim(obs, "shop_tab", boxPtr); target != nil {
					mismatchesBefore := rt.labelMismatchBlocks
					tapped, tErr := rt.Tap(ctx, obs, target.point, "Shop tab", TapOptions{
						CoordSource:  target.source,
						ExpectLabels: TikTokExpectedLabels["shop_tab"],
					})
					if tErr != nil {
						return false, nil, "", tErr
					}
					if !tapped && rt.labelMismatchBlocks > mismatchesBefore {
						if err := miss("Shop tab point is labelled as something else", "Open the TikTok Shop search input page: from the video feed tap the Shop tab at the top, then tap the search box at the top of the Shop page."); err != nil {
							return false, nil, "", err
						}
					}
					continue
				}
			}
			pSearch := a["shop_search_present"]
			bSearch := a["shop_search"]
			if page == "shop_home" && located(&pSearch, bSearch, "shop_search", false) && bSearch.Box != nil {
				backs = 0
				if _, err := rt.Tap(ctx, obs, JevBoxCenter(*bSearch.Box), "Shop search box", TapOptions{
					CoordSource: CoordJevBox,
				}); err != nil {
					return false, nil, "", err
				}
				continue
			}
			conf := 0.0
			if a["page"].Confidence != nil {
				conf = *a["page"].Confidence
			}
			if err := miss(fmt.Sprintf("page %s (%s %.2f) has no usable control", page, a["page"].Choice, conf), "Open the TikTok Shop search input page: from the video feed tap the Shop tab at the top, then tap the search box at the top of the Shop page."); err != nil {
				return false, nil, "", err
			}

		case goalType:
			if page == "results_grid" {
				setGoal(goalResults)
				continue
			}
			if page != "search_input" {
				if err := miss(fmt.Sprintf("expected the search page, saw %s", page), "Go back to the TikTok Shop search input page (the search text field with the keyboard). Do not type anything."); err != nil {
					return false, nil, "", err
				}
				if misses == 0 {
					setGoal(goalReachSearch)
				}
				continue
			}
			fieldText, hasField := searchFieldText(obs)
			jevField := a["field_has_keyword"].Noul
			verified := (hasField && strings.EqualFold(fieldText, keyword)) || (!hasField && jevField >= T.Popup)
			wrong := (!verified && jevField < 0.5)
			if !hasField {
				wrong = jevField <= 1-T.Popup
			}
			if verified || (!wrong && typed > 0 && jevField >= 0.5) {
				treeNote := "n/a"
				if hasField {
					treeNote = fmt.Sprintf("%q", fieldText)
				}
				rt.Decide(fmt.Sprintf("field holds the keyword (tree: %s, jev %.2f); submit", treeNote, jevField))
				setGoal(goalResults)
				if _, err := rt.Key(ctx, driver.KeyEnter, "submit search", nil); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if typed < 2 {
				treeNote := "(no tree)"
				if hasField {
					treeNote = fmt.Sprintf("%q", fieldText)
				}
				rt.Decide(fmt.Sprintf("field text %s is not the keyword; (re)type", treeNote))
				if err := typeKeyword(); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if err := miss("keyword could not be verified in the field", fmt.Sprintf("Make the search field at the top of this TikTok Shop search page contain exactly %q, then stop without submitting.", keyword)); err != nil {
				return false, nil, "", err
			}
			typed = 1

		case goalResults:
			if page == "results_grid" {
				if !epochCounted {
					searchEpoch++
					epochCounted = true
					if searchEpoch > 1 {
						rt.Decide(fmt.Sprintf("search %d: a new results grid, positions restart", searchEpoch))
					}
				}
				if a["field_has_keyword"].Noul <= 1-T.Popup {
					rt.Decide(fmt.Sprintf("warning: results page query may differ from the keyword (jev %.2f)", a["field_has_keyword"].Noul))
				}
				setGoal(goalPick)
				done, res, err := runPick(obs, a)
				if err != nil {
					return false, nil, "", err
				}
				if done {
					return true, res, fmt.Sprintf("collected %d links (no new items after %d consecutive scrolls)", len(items), scrollsWithoutNewItem), nil
				}
				continue
			}
			if page == "search_input" {
				pBtn := a["search_button_present"]
				bBtn := a["search_button"]
				if misses == 0 && located(&pBtn, bBtn, "search_button", false) && bBtn.Box != nil {
					misses++
					if _, err := rt.Tap(ctx, obs, JevBoxCenter(*bBtn.Box), "Search button", TapOptions{CoordSource: CoordJevBox}); err != nil {
						return false, nil, "", err
					}
					continue
				}
				if err := miss("search did not submit", fmt.Sprintf("Submit the search on this TikTok Shop search page by tapping its Search button. Do not change the text in the field (%q).", keyword)); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if err := miss(fmt.Sprintf("expected search results, saw %s", page), fmt.Sprintf("Show the TikTok Shop product search results for %q (the results grid).", keyword)); err != nil {
				return false, nil, "", err
			}

		case goalPick, goalReturn:
			if shareOpen {
				if _, err := back(obs, a, "close share panel"); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if page == "results_grid" {
				backs = 0
				videoBacks = 0
				setGoal(goalPick)
				done, res, err := runPick(obs, a)
				if err != nil {
					return false, nil, "", err
				}
				if done {
					return true, res, fmt.Sprintf("collected %d links (no new items after %d consecutive scrolls)", len(items), scrollsWithoutNewItem), nil
				}
				continue
			}
			if page == "product_detail" || page == "video_feed" || (page == "other" && uncertainRestarts < 2) {
				backs++
				if backs > 4 {
					backs = 0
					if err := miss("could not return to the results grid", fmt.Sprintf("Go back to the TikTok Shop search results grid for %q using the back key.", keyword)); err != nil {
						return false, nil, "", err
					}
					continue
				}
				if page == "video_feed" {
					videoBacks++
					if videoBacks > 2 {
						rt.Decide("still on a video after two BACKs: search again")
						videoBacks = 0
						setGoal(goalReachSearch)
						newPage()
						resetScrolls()
						typed = 0
						continue
					}
				}
				ok, err := back(obs, a, "return from "+page)
				if err != nil {
					return false, nil, "", err
				}
				if !ok {
					setGoal(goalReachSearch)
					newPage()
					resetScrolls()
					typed = 0
				}
				continue
			}
			if page == "search_input" {
				rt.Decide("back at the search page: search again (seen products are skipped by ID)")
				newPage()
				resetScrolls()
				typed = 0
				setGoal(goalType)
				if err := typeKeyword(); err != nil {
					return false, nil, "", err
				}
				continue
			}
			if page == "shop_home" {
				setGoal(goalReachSearch)
				newPage()
				resetScrolls()
				typed = 0
				continue
			}
			if err := miss(fmt.Sprintf("expected the results grid, saw %s", page), fmt.Sprintf("Go back to the TikTok Shop search results grid for %q using the back key.", keyword)); err != nil {
				return false, nil, "", err
			}

		case goalOpenShare, goalCopy:
			if page == "product_detail" && card != nil && card.relevance == nil {
				rel := a["relevant"].Noul
				card.relevance = &rel
			}
			sheet := isSheet(obs, a, page)
			if sheet && card != nil {
				card.sheet = true
			}
			if page == "product_detail" && !shareOpen && a["share_open"].Noul < 0.5 && card != nil {
				card.productFrame = &cardFrame{img: obs.Screen.Source, step: obs.Step.Index}
			}

			pCopy := a["copy_link_present"]
			bCopy := a["copy_link"]
			if shareOpen || (goal == goalCopy && a["share_open"].Noul >= 0.5 && located(&pCopy, bCopy, "copy_link", false)) {
				setGoal(goalCopy)
				var copyBox *JevAnswer
				if located(&pCopy, bCopy, "copy_link", false) {
					copyBox = &bCopy
				}
				if copyTarget := aim(obs, "copy_link", copyBox); copyTarget != nil {
					before, err := rt.ReadClipboard(ctx)
					if err != nil {
						return false, nil, "", err
					}
					tapped, tErr := rt.Tap(ctx, obs, copyTarget.point, "Copy link", TapOptions{
						SettleDelay:  min(rt.settleDelay, rt.clipboardPollInterval),
						CoordSource:  copyTarget.source,
						ExpectLabels: TikTokExpectedLabels["copy_link"],
					})
					if tErr != nil {
						return false, nil, "", tErr
					}
					if !tapped {
						if _, err := failCardShareOrCopy(obs, a, false, "Copy link tap refused", "Tap \"Copy link\" in the open share panel. Do not tap any friend, contact or other app."); err != nil {
							return false, nil, "", err
						}
						continue
					}
					link, cErr := takeClipboard(before)
					if cErr != nil {
						return false, nil, "", cErr
					}
					if link == "" {
						if beforeLink, ok := ExtractTikTokURL(before); ok {
							for _, it := range items {
								if it.Link == beforeLink {
									duplicates = append(duplicates, it.ProductID)
									rt.Decide("Copy link produced a link already collected; duplicate product, not counted")
									card = nil
									if err := updatePartial(); err != nil {
										return false, nil, "", err
									}
									setGoal(goalReturn)
									if _, err := back(obs, a, "back to results"); err != nil {
										return false, nil, "", err
									}
									goto nextObs
								}
							}
						}
						if _, err := failCardShareOrCopy(obs, a, false, "clipboard has no fresh link after Copy link", "Tap \"Copy link\" in the open share panel. Do not tap any friend, contact or other app."); err != nil {
							return false, nil, "", err
						}
						continue
					}
					isDupLink := false
					if pid, ok := ProductIDFromURL(link); ok && seen[pid] {
						isDupLink = true
					} else {
						for _, it := range items {
							if it.Link == link {
								isDupLink = true
								break
							}
						}
					}
					if _, hasID := ProductIDFromURL(link); !hasID && len(items)+1 < params.Count {
						// Even if this link resolves to a new product, more items are still needed,
						// so overlap HTTP short-link expansion with gallery capture, BACK, and the next Observe().
						copiedCard := card
						copiedEpoch := searchEpoch
						card = nil
						ch := make(chan LinkResolution, 1)
						pendingResolve = &pendingLinkResolve{
							link:  link,
							card:  copiedCard,
							epoch: copiedEpoch,
							ch:    ch,
						}
						go func(u string) {
							ch <- rt.resolveLinkOnly(ctx, u)
						}(link)
						if !isDupLink {
							captureGalleryFrames(obs, copiedCard)
						}
						setGoal(goalReturn)
						if _, bErr := back(obs, a, "back to results"); bErr != nil {
							if ctx.Err() == nil {
								_, _ = flushPendingResolve(false)
							}
							return false, nil, "", bErr
						}
						continue
					}
					if !isDupLink {
						captureGalleryFrames(obs, card)
					}
					done, sErr := store(link)
					if sErr != nil {
						return false, nil, "", sErr
					}
					if done {
						res, err := buildResult(false)
						if err != nil {
							return false, nil, "", err
						}
						return true, res, fmt.Sprintf("collected %d links", len(items)), nil
					}
					setGoal(goalReturn)
					if _, err := back(obs, a, "back to results"); err != nil {
						return false, nil, "", err
					}
					continue
				}
				conf := 0.0
				if bCopy.Confidence != nil {
					conf = *bCopy.Confidence
				}
				if _, err := failCardShareOrCopy(obs, a, false, fmt.Sprintf("Copy link not located (box %.2f)", conf), "Tap \"Copy link\" in the open share panel. Do not tap any friend, contact or other app."); err != nil {
					return false, nil, "", err
				}
				continue
			}

			if page == "product_detail" {
				if goal == goalCopy && shareWaits < 2 {
					shareWaits++
					rt.Decide("share panel not open yet after tapping Share; wait")
					if err := rt.Sleep(ctx, min(rt.shareSettleDelay, 800*time.Millisecond)); err != nil {
						return false, nil, "", err
					}
					continue
				}
				if goal == goalCopy {
					rt.Decide("share panel not open after tapping Share; re-tap Share")
					setGoal(goalOpenShare)
				}
				if sheet {
					actName := "activity unknown"
					if obs.App != nil && obs.App.Activity != "" {
						parts := strings.Split(obs.App.Activity, ".")
						actName = parts[len(parts)-1]
					}
					rt.Decide(fmt.Sprintf("product half sheet over a video (%s, sheet %.2f)", actName, a["product_sheet"].Noul))
					if shareTaps < 3 {
						candidates := sheetShareCandidates(obs, a)
						for i := 0; i < len(candidates) && i < 3; i++ {
							cand := candidates[i]
							blocksBefore := rt.visualGuardBlocks
							confirmQ := SheetShareConfirm
							tapped, tErr := rt.Tap(ctx, obs, cand.point, "sheet Share icon", TapOptions{
								SettleDelay:  rt.shareSettleDelay,
								VisualCheck:  "always",
								Confirm:      &confirmQ,
								CoordSource:  cand.source,
								ExpectLabels: TikTokExpectedLabels["sheet_share_icon"],
							})
							if tErr != nil {
								return false, nil, "", tErr
							}
							if tapped {
								if card != nil {
									card.shareFrame = &cardFrame{img: obs.Screen.Source, step: obs.Step.Index}
								}
								shareTaps++
								shareWaits = 0
								setGoal(goalCopy)
								break
							}
							leftPt := RatioPoint{X: cand.point.X - SheetIconSpacing, Y: cand.point.Y}
							if rt.visualGuardBlocks > blocksBefore && leftPt.X > 0.5 {
								already := false
								for _, other := range candidates {
									if math.Abs(other.point.X-leftPt.X) < 0.015 {
										already = true
										break
									}
								}
								if !already {
									rt.Decide(fmt.Sprintf("sheet Share candidate (%.2f, %.2f) was refused as a forbidden control; try one icon to its left", cand.point.X, cand.point.Y))
									candidates = append(candidates, aimResult{point: leftPt, source: CoordDerived})
								}
							}
						}
						if goal == goalCopy {
							continue
						}
					}
					conf := 0.0
					if a["sheet_share_icon"].Confidence != nil {
						conf = *a["sheet_share_icon"].Confidence
					}
					if _, err := failCardShareOrCopy(obs, a, shareTaps >= 3, fmt.Sprintf("sheet Share icon not usable (box %.2f)", conf), "Open the share panel (\"Send to\") of this product with the curved-arrow Share icon at the top-right of the product sheet, the icon left of the shopping cart. Never tap the shopping cart."); err != nil {
						return false, nil, "", err
					}
					continue
				}

				pShare := a["share_icon_present"]
				bShare := a["share_icon"]
				var shareBox *JevAnswer
				if located(&pShare, bShare, "share_icon", false) {
					shareBox = &bShare
				}
				shareTarget := aim(obs, "share_icon", shareBox)
				usedTreeFallback := false
				if shareTarget == nil && shareTaps < 3 {
					lookup := FindTreeTarget(obs.Tree, TikTokExpectedLabels["share_icon"], CenterRegion{X: rng(0.5, 1), Y: rng(0, 0.70)})
					if lookup.Found != nil {
						rt.Decide(fmt.Sprintf("share_icon fallback from the UI tree (%q)", lookup.Found.Label))
						shareTarget = &aimResult{point: lookup.Found.Point, source: CoordTree}
						usedTreeFallback = true
					}
				}
				if shareTarget != nil && shareTaps < 3 {
					shareTaps++
					shareWaits = 0
					shareConf := 0.0
					if bShare.Confidence != nil {
						shareConf = *bShare.Confidence
					}
					jevShareUsable := pShare.Noul >= T.Present && shareConf >= T.Box && shareBox != nil
					tapOpts := TapOptions{
						SettleDelay:  rt.shareSettleDelay,
						CoordSource:  shareTarget.source,
						ExpectLabels: TikTokExpectedLabels["share_icon"],
					}
					if usedTreeFallback || (!jevShareUsable && shareTarget.source == CoordTree) {
						confirmQ := SheetShareConfirm
						tapOpts.VisualCheck = "always"
						tapOpts.Confirm = &confirmQ
					}
					tapped, tErr := rt.Tap(ctx, obs, shareTarget.point, "Share icon", tapOpts)
					if tErr != nil {
						return false, nil, "", tErr
					}
					if tapped {
						if card != nil {
							card.shareFrame = &cardFrame{img: obs.Screen.Source, step: obs.Step.Index}
						}
						setGoal(goalCopy)
					}
					continue
				}
				conf := 0.0
				if bShare.Confidence != nil {
					conf = *bShare.Confidence
				}
				if _, err := failCardShareOrCopy(obs, a, shareTaps >= 3, fmt.Sprintf("Share icon not usable (box %.2f)", conf), "Open the share panel (\"Send to\") of this TikTok Shop product with the Share arrow icon in the top bar."); err != nil {
					return false, nil, "", err
				}
				continue
			}

			if page == "video_feed" {
				setGoal(goalReturn)
				if tappedCard {
					rt.Decide(fmt.Sprintf("card opened a %s, not a product; one BACK to skip it", page))
					card = nil
					if _, err := back(obs, a, "leave "+page+" opened by the card"); err != nil {
						return false, nil, "", err
					}
				} else {
					rt.Decide(fmt.Sprintf("on a %s without a fresh card tap; return to the grid", page))
				}
				continue
			}
			if page == "results_grid" {
				rt.Decide("still on the grid after the card tap; next card on the next observation")
				card = nil
				setGoal(goalPick)
				continue
			}
			if err := miss(fmt.Sprintf("expected a product page, saw %s", page), fmt.Sprintf("Go back to the TikTok Shop search results grid for %q using the back key.", keyword)); err != nil {
				return false, nil, "", err
			}
			if misses == 0 {
				setGoal(goalReturn)
			}
		}
	nextObs:
	}
}

func galleryCropHash(img image.Image, sheet bool) string {
	if img == nil {
		return ""
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return ""
	}
	y0Ratio, y1Ratio := 0.18, 0.46
	if sheet {
		y0Ratio, y1Ratio = 0.38, 0.60
	}
	x0 := b.Min.X + int(math.Round(0.05*float64(w)))
	x1 := b.Min.X + int(math.Round(0.95*float64(w)))
	y0 := b.Min.Y + int(math.Round(y0Ratio*float64(h)))
	y1 := b.Min.Y + int(math.Round(y1Ratio*float64(h)))
	if x1 <= x0 || y1 <= y0 {
		return ""
	}
	hasher := sha256.New()
	if rgba, ok := img.(*image.RGBA); ok {
		for y := y0; y < y1; y++ {
			off0 := rgba.PixOffset(x0, y)
			off1 := rgba.PixOffset(x1, y)
			_, _ = hasher.Write(rgba.Pix[off0:off1])
		}
	} else if nrgba, ok := img.(*image.NRGBA); ok {
		for y := y0; y < y1; y++ {
			off0 := nrgba.PixOffset(x0, y)
			off1 := nrgba.PixOffset(x1, y)
			_, _ = hasher.Write(nrgba.Pix[off0:off1])
		}
	} else {
		var buf [4]byte
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				r, g, bl, a := img.At(x, y).RGBA()
				buf[0] = byte(r >> 8)
				buf[1] = byte(g >> 8)
				buf[2] = byte(bl >> 8)
				buf[3] = byte(a >> 8)
				_, _ = hasher.Write(buf[:])
			}
		}
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func searchFieldText(obs *Observation) (string, bool) {
	if obs.Tree == nil {
		return "", false
	}
	for _, el := range obs.Tree.Elements {
		if el.Role == screen.RoleInput || el.Has(screen.StateEditable) {
			if el.Content != "" {
				return strings.TrimSpace(el.Content), true
			}
			if el.Hint != "" {
				return "", true
			}
			return strings.TrimSpace(el.Label), true
		}
	}
	return "", false
}
