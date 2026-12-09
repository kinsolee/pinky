package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DIYgod/pinky/internal/approval"
	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/policy"
	"github.com/DIYgod/pinky/internal/screen"
)

// ClipboardRequest is phone_clipboard.
type ClipboardRequest struct {
	Call
	Action string // read (default) or write
	Text   string // for write: text to place on the clipboard
}

const clipboardRule = "Clipboard"

// Clipboard implements phone_clipboard.
func (s *Session) Clipboard(ctx context.Context, req ClipboardRequest) *Result {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "read"
	}
	if action != "read" && action != "write" {
		return errResult(ErrInvalidArgument, "action must be read or write.")
	}
	if action == "write" && utf8.RuneCountInString(req.Text) > MaxTextLen {
		return errResult(ErrInvalidArgument, "text is too long (at most %d characters).", MaxTextLen)
	}
	l, res := s.acquire(req.Device)
	if res != nil {
		return res
	}
	defer s.done(l)
	g := s.g
	ctx, cancel := g.callCtx(ctx, l)
	defer cancel()
	if res := g.gate(l, req.ApprovalID, action == "write"); res != nil {
		return g.finish(l, res)
	}
	d := l.dev
	scope := g.scopeOf(s)
	if scope.Mode == ScopeWatchOnly {
		return g.finish(l, errResult(ErrScopeDenied, "This agent may only watch the screen: the person gave it watch-only access."))
	}
	start := time.Now()
	if action == "write" {
		args := argsJSON(map[string]any{"action": "write", "chars": utf8.RuneCountInString(req.Text)})
		if scope.Mode == ScopeReadOnly {
			res := errResult(ErrScopeDenied, "This agent may only read: the person gave it read-only access.")
			g.recordClipboard(l, args, "Outside the scope: write clipboard", res, start)
			return g.finish(l, res)
		}
		if g.policy.ReadOnly(d.id) {
			res := &Result{Status: StatusBlocked, Rule: policy.RuleReadOnly, Message: "Read-only mode is on, so the clipboard stays as it is."}
			g.recordClipboard(l, args, "Blocked by “"+policy.RuleReadOnly+"”: write clipboard", res, start)
			return g.finish(l, res)
		}
		dev := g.driverOf(d)
		if dev == nil {
			return g.finish(l, errResult(ErrDeviceOffline, "%s is offline.", d.name()))
		}
		cb, ok := dev.(driver.Clipboard)
		if !ok {
			return g.finish(l, errResult(ErrUnsupported, "Pinky cannot write the clipboard on %s.", d.name()))
		}
		if err := cb.SetClipboard(ctx, req.Text); err != nil {
			res := g.filesError(l, err)
			g.recordClipboard(l, args, "Failed: write clipboard", res, start)
			return g.finish(l, res)
		}
		n := utf8.RuneCountInString(req.Text)
		res := &Result{Status: StatusSettled, Message: fmt.Sprintf("Wrote %s to the clipboard.", count(n, "character"))}
		g.recordClipboard(l, args, fmt.Sprintf("Wrote clipboard (%d chars)", n), res, start)
		return g.finish(l, res)
	}

	args := argsJSON(map[string]any{"action": "read"})
	dev := g.driverOf(d)
	if dev == nil {
		return g.finish(l, errResult(ErrDeviceOffline, "%s is offline.", d.name()))
	}
	cb, ok := dev.(driver.Clipboard)
	if !ok {
		return g.finish(l, errResult(ErrUnsupported, "Pinky cannot read the clipboard on %s.", d.name()))
	}
	if p := g.policy.Preset(); p == policy.PresetCommits || p == policy.PresetEvery {
		if res := g.askForClipboard(ctx, l, req, args); res != nil {
			return g.finish(l, res)
		}
	}
	text, err := cb.Clipboard(ctx)
	if err != nil {
		res := g.filesError(l, err)
		g.recordClipboard(l, args, "Failed: read clipboard", res, start)
		return g.finish(l, res)
	}
	if g.policy.HideCodes() {
		text = maskClipboardCodes(text)
	}
	n := utf8.RuneCountInString(text)
	msg := "The clipboard is empty."
	if n > 0 {
		msg = fmt.Sprintf("Read %s from the clipboard.", count(n, "character"))
	}
	res = &Result{Status: StatusSettled, ClipboardRead: true, Clipboard: text, Message: msg}
	g.recordClipboard(l, args, fmt.Sprintf("Read clipboard (%d chars)", n), res, start)
	return g.finish(l, res)
}

func maskClipboardCodes(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || isSingleHTTPURL(trimmed) {
		return text
	}
	return policy.MaskCodes(text)
}

func isSingleHTTPURL(s string) bool {
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (g *Gateway) askForClipboard(ctx context.Context, l *lease, req ClipboardRequest, args string) *Result {
	g.mu.Lock()
	granted := l.clipboardGranted
	g.mu.Unlock()
	if granted {
		return nil
	}
	s := l.session
	b := approval.Binding{Session: s.id, Device: l.dev.id, Lease: l.id, Tool: "phone_clipboard", Args: digest("read")}
	id := req.ApprovalID
	if id != "" {
		if res := g.checkApproval(id, b); res != nil {
			if res.Error != "" {
				return res
			}
			id = ""
		}
	}
	var info approval.Info
	if id == "" {
		title := fmt.Sprintf("Read the clipboard of %s?", l.dev.name())
		detail := s.agent.Name + " · " + l.task.title
		if i := strings.TrimSpace(req.Intent); i != "" {
			detail = s.agent.Name + " · " + i
		}
		info = g.approvals.Open(approval.Request{Kind: approval.KindAction, Binding: b, Rule: clipboardRule, Title: title,
			Detail: detail, Agent: s.agent.Name, TaskID: l.task.id, DeviceName: l.dev.name()})
		if res := g.afterOpen(l, info); res != nil {
			return res
		}
		g.openStep(l, info, "phone_clipboard", args, "Waiting for you: "+strings.TrimSuffix(title, "?"), screen.Rect{}, screen.Point{}, "")
	} else {
		info, _ = g.approvals.Get(id)
	}
	out, err := g.waitApproval(ctx, l, info.ID, info, req.Progress)
	if errors.Is(err, errTaken) {
		return takenResult(info.ID)
	}
	if err != nil {
		return g.cancelled(l, info.ID)
	}
	switch {
	case out.State == approval.Open:
		return g.pendingResult(l, info)
	case out.State == approval.Withdrawn:
		g.closeStep(info.ID, string(StatusDenied), 0)
		return g.withdrawnResult(l, out)
	}
	g.recordDecision(info, out)
	if !out.Decision.Allows() {
		g.closeStep(info.ID, string(StatusDenied), out.Waited)
		return &Result{Status: StatusDenied, Rule: clipboardRule, Note: denyNote(out),
			Message: "The person did not allow reading the clipboard."}
	}
	g.closeStep(info.ID, "allowed", out.Waited)
	if out.Decision != approval.AllowOnce {
		g.mu.Lock()
		l.clipboardGranted = true
		g.mu.Unlock()
	}
	return nil
}

func (g *Gateway) recordClipboard(l *lease, args, text string, res *Result, start time.Time) {
	status := string(res.Status)
	if res.Error != "" {
		status = string(res.Error)
	}
	g.addStep(l, StepView{Tool: "phone_clipboard", Args: args, Text: text, Status: status, At: start, Elapsed: time.Since(start)})
}
