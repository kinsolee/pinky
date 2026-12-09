package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/DIYgod/pinky/internal/flow"
	"github.com/DIYgod/pinky/internal/policy"
	"github.com/DIYgod/pinky/internal/screen"
)

// FlowRequest is phone_flow_run.
type FlowRequest struct {
	Call
	Flow         string
	Keyword      string
	Count        int
	SkipAds      bool
	MaxSteps     int
	TimeBudgetMS int
	SettleMS     int
	Launch       string
	RunDir       string
}

// FlowResult is the structured summary returned by phone_flow_run.
type FlowResult struct {
	Flow            string                          `json:"flow"`
	Playbook        string                          `json:"playbook"`
	Status          flow.RunStatus                  `json:"status"`
	Success         bool                            `json:"success"`
	Reason          string                          `json:"reason,omitempty"`
	Keyword         string                          `json:"keyword"`
	Steps           int                             `json:"steps"`
	JevCalls        int                             `json:"jev_calls"`
	DurationMS      int64                           `json:"duration_ms"`
	RunDir          string                          `json:"run_dir,omitempty"`
	ReportPath      string                          `json:"report_path,omitempty"`
	NoResults       bool                            `json:"no_results,omitempty"`
	Links           []string                        `json:"links"`
	ProductIDs      []string                        `json:"product_ids"`
	Items           []flow.TiktokShopLinkItem       `json:"items"`
	Duplicates      []string                        `json:"duplicates,omitempty"`
	LiveRoomEntries int                             `json:"live_room_entries,omitempty"`
	Unresolved      []flow.TiktokShopUnresolvedLink `json:"unresolved,omitempty"`
	SearchEpochs    int                             `json:"search_epochs,omitempty"`
	Researched      bool                            `json:"researched,omitempty"`
}

// RunFlow implements phone_flow_run: it executes a native flow directly on
// the leased driver.Device while respecting session, scope, policy, and
// device action-lock concurrency boundaries.
func (s *Session) RunFlow(ctx context.Context, req FlowRequest) *Result {
	flowName := strings.ToLower(strings.TrimSpace(req.Flow))
	if flowName != "tiktok-shop-links" {
		return errResult(ErrInvalidArgument, "unsupported flow %q: supported flows: tiktok-shop-links.", req.Flow)
	}
	keyword := strings.TrimSpace(req.Keyword)
	if keyword == "" {
		return errResult(ErrInvalidArgument, "keyword is required.")
	}
	count := req.Count
	if count == 0 {
		count = 3
	}
	if count < 1 || count > 10 {
		return errResult(ErrInvalidArgument, "count must be between 1 and 10.")
	}
	maxSteps := req.MaxSteps
	if maxSteps == 0 {
		maxSteps = flow.DefaultMaxSteps
	}
	if maxSteps < 0 {
		return errResult(ErrInvalidArgument, "max_steps must be positive.")
	}
	timeBudgetMS := req.TimeBudgetMS
	if timeBudgetMS == 0 {
		timeBudgetMS = int(flow.DefaultTimeBudget.Milliseconds())
	}
	if timeBudgetMS < 0 {
		return errResult(ErrInvalidArgument, "time_budget_ms must be positive.")
	}
	settleMS := req.SettleMS
	if settleMS == 0 {
		settleMS = int(flow.DefaultSettleDelay.Milliseconds())
	}
	if settleMS < 0 {
		return errResult(ErrInvalidArgument, "settle_ms must be 0 or more.")
	}
	launch := flow.LaunchMode(strings.ToLower(strings.TrimSpace(req.Launch)))
	if launch == "" {
		launch = flow.LaunchRestart
	}
	switch launch {
	case flow.LaunchRestart, flow.LaunchIfNeeded, flow.LaunchNever:
	default:
		return errResult(ErrInvalidArgument, "launch must be restart, if-needed or never.")
	}

	l, res := s.acquire(req.Device)
	if res != nil {
		return res
	}
	defer s.done(l)

	g := s.g
	if res := g.gate(l, req.ApprovalID, true); res != nil {
		return g.finish(l, res)
	}

	d := l.dev
	start := time.Now()
	args := argsJSON(map[string]any{
		"flow":           flowName,
		"keyword":        keyword,
		"count":          count,
		"skip_ads":       req.SkipAds,
		"max_steps":      maxSteps,
		"time_budget_ms": timeBudgetMS,
		"settle_ms":      settleMS,
		"launch":         string(launch),
	})

	scope := g.scopeOf(s)
	switch scope.Mode {
	case ScopeWatchOnly:
		res := errResult(ErrScopeDenied, "This agent may only watch the screen: the person gave it watch-only access.")
		g.recordFlow(l, args, "Outside the scope: run flow "+flowName, res, start)
		return g.finish(l, res)
	case ScopeReadOnly:
		res := errResult(ErrScopeDenied, "This agent may only read: the person gave it read-only access.")
		g.recordFlow(l, args, "Outside the scope: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	g.mu.Lock()
	readOnly := l.readOnly
	taskApps := append([]string(nil), l.apps...)
	g.mu.Unlock()
	if readOnly || g.policy.ReadOnly(d.id) {
		res := &Result{Status: StatusBlocked, Rule: policy.RuleReadOnly, Message: "Read-only mode is on, so Pinky cannot run flows."}
		g.recordFlow(l, args, "Blocked by “"+policy.RuleReadOnly+"”: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	targetApp := screen.App{ID: flow.TikTokPackage, Name: "TikTok"}
	if scope.Mode == ScopeApps && !appListed(targetApp, scope.Apps) {
		res := errResult(ErrScopeDenied, "%s is outside this agent's scope.", appLabel(targetApp))
		g.recordFlow(l, args, "Outside the scope: run flow "+flowName, res, start)
		return g.finish(l, res)
	}
	if len(taskApps) > 0 && !appListed(targetApp, taskApps) {
		res := errResult(ErrScopeDenied, "%s is not in this task's app list (%s).", appLabel(targetApp), strings.Join(taskApps, ", "))
		g.recordFlow(l, args, "Outside the scope: run flow "+flowName, res, start)
		return g.finish(l, res)
	}
	if rule, blocked := g.policy.Blocked(targetApp); blocked && !g.allows(l, targetApp) {
		res := &Result{Status: StatusBlocked, Rule: rule, Message: fmt.Sprintf("%s is blocked by the rule %q.", appLabel(targetApp), rule)}
		g.recordFlow(l, args, "Blocked by “"+rule+"”: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	jevClient, err := flow.NewJevClient(flow.JevConfigFromEnv())
	if err != nil {
		res := errResult(ErrInternal, "%s", flow.RedactSensitiveText(err.Error()))
		g.recordFlow(l, args, "Failed: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	// Ready the target screen (background display or wake main screen) before
	// taking d.act, since openBackground acquires d.act itself.
	g.readyScreen(l.ctx, l)

	waitCtx, waitCancel := mergeCtx(ctx, l.ctx)
	defer waitCancel()
	if !lockWithin(waitCtx, &d.act, g.opt.CallBudget) {
		if ctx.Err() != nil {
			return g.finish(l, errResult(ErrInternal, "The call was cancelled. Nothing was done."))
		}
		return g.finish(l, busyOutOfTime(g.opt.CallBudget))
	}
	defer d.act.Unlock()

	if res := g.gateHeld(l, req.ApprovalID, true); res != nil {
		return g.finish(l, res)
	}
	if rule, blocked := g.policy.Blocked(targetApp); blocked && !g.allows(l, targetApp) {
		res := &Result{Status: StatusBlocked, Rule: rule, Message: fmt.Sprintf("%s is blocked by the rule %q.", appLabel(targetApp), rule)}
		g.recordFlow(l, args, "Blocked by “"+rule+"”: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	flowCtx, flowCancel := mergeCtx(ctx, l.ctx)
	defer flowCancel()

	g.mu.Lock()
	dev, _ := g.screenOfLocked(d)
	if dev == nil {
		g.mu.Unlock()
		return g.finish(l, errResult(ErrDeviceOffline, "%s is offline.", d.name()))
	}
	d.inflight = flowCancel
	g.inputLocked(d)
	g.pauseVideoLocked(d)
	l.after, l.afterAt = nil, time.Time{}
	g.oweSettleLocked(d, time.Now())
	serial := d.id
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		d.inflight = nil
		g.inputLocked(d)
		l.after, l.afterAt = nil, time.Time{}
		g.oweSettleLocked(d, time.Now())
		g.mu.Unlock()
	}()

	params := flow.DefaultTiktokShopLinksParams(keyword)
	params.Count = count
	params.SkipAds = req.SkipAds

	opts := flow.FlowOptions{
		Serial:      serial,
		PlaybookID:  flowName,
		Device:      dev,
		Jev:         jevClient,
		MaxSteps:    maxSteps,
		TimeBudget:  time.Duration(timeBudgetMS) * time.Millisecond,
		SettleDelay: time.Duration(settleMS) * time.Millisecond,
		LaunchMode:  launch,
		RunDir:      strings.TrimSpace(req.RunDir),
	}

	out, err := flow.RunTikTokShopLinks(flowCtx, opts, params)
	if err != nil {
		res := errResult(ErrInternal, "%s", flow.RedactSensitiveText(err.Error()))
		g.recordFlow(l, args, "Failed: run flow "+flowName, res, start)
		return g.finish(l, res)
	}

	flowRes := sanitizeFlowResult(flowName, keyword, out)

	g.mu.Lock()
	personTookOver := d.person
	firstTakeover := false
	if personTookOver && !l.tookOverSeen {
		l.tookOverSeen = true
		firstTakeover = true
	}
	g.mu.Unlock()

	if personTookOver && out.Status == flow.StatusAborted {
		st := StatusPaused
		msg := "The person is in control and the flow stopped. Call phone_handoff to wait for control."
		if firstTakeover {
			st = StatusTookOver
			msg = "The person took over the phone during the flow. Call phone_handoff to wait for control."
		}
		res := &Result{Status: st, Flow: flowRes, Message: msg}
		g.recordFlow(l, args, fmt.Sprintf("Interrupted by takeover: flow %s (%d items)", flowName, len(flowRes.Items)), res, start)
		return g.finish(l, res)
	}

	msg := fmt.Sprintf("Flow %s %s: %d item(s) collected in %d step(s).", flowName, out.Status, len(flowRes.Items), flowRes.Steps)
	if flowRes.Reason != "" {
		msg = fmt.Sprintf("Flow %s %s (%s): %d item(s) collected in %d step(s).", flowName, out.Status, flowRes.Reason, len(flowRes.Items), flowRes.Steps)
	}
	res = &Result{
		Status:  StatusSettled,
		Flow:    flowRes,
		Message: msg,
	}
	g.recordFlow(l, args, fmt.Sprintf("Flow %s %s (%d items, %d steps)", flowName, out.Status, len(flowRes.Items), flowRes.Steps), res, start)
	return g.finish(l, res)
}

func sanitizeFlowResult(flowName, keyword string, out *flow.RunOutput) *FlowResult {
	fr := &FlowResult{
		Flow:       flowName,
		Playbook:   out.Playbook,
		Status:     out.Status,
		Success:    out.Success,
		Reason:     flow.RedactSensitiveText(out.Reason),
		Keyword:    keyword,
		Steps:      out.Steps,
		JevCalls:   out.JevCalls,
		DurationMS: out.DurationMs,
		RunDir:     out.RunDir,
		ReportPath: out.ReportPath,
		Links:      []string{},
		ProductIDs: []string{},
		Items:      []flow.TiktokShopLinkItem{},
	}
	if tr, ok := out.Result.(*flow.TiktokShopLinksResult); ok && tr != nil {
		if tr.Keyword != "" {
			fr.Keyword = tr.Keyword
		}
		fr.NoResults = tr.NoResults
		fr.LiveRoomEntries = tr.LiveRoomEntries
		fr.SearchEpochs = tr.SearchEpochs
		fr.Researched = tr.Researched
		if len(tr.Duplicates) > 0 {
			fr.Duplicates = append([]string(nil), tr.Duplicates...)
		}
		if len(tr.ProductIDs) > 0 {
			fr.ProductIDs = append([]string(nil), tr.ProductIDs...)
		}
		for _, l := range tr.Links {
			fr.Links = append(fr.Links, flow.RedactURL(l))
		}
		for _, item := range tr.Items {
			cp := item
			cp.Link = flow.RedactURL(item.Link)
			cp.FinalURL = flow.RedactURL(item.FinalURL)
			fr.Items = append(fr.Items, cp)
		}
		for _, u := range tr.Unresolved {
			cp := u
			cp.Link = flow.RedactURL(u.Link)
			cp.Reason = flow.RedactSensitiveText(u.Reason)
			fr.Unresolved = append(fr.Unresolved, cp)
		}
	}
	return fr
}

func (g *Gateway) recordFlow(l *lease, args, text string, res *Result, start time.Time) {
	status := string(res.Status)
	if res.Error != "" {
		status = string(res.Error)
	}
	g.addStep(l, StepView{
		Tool:    "phone_flow_run",
		Args:    args,
		Text:    flow.RedactSensitiveText(text),
		Status:  status,
		At:      start,
		Elapsed: time.Since(start),
	})
}
