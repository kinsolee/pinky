package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DIYgod/pinky/internal/gateway"
	"github.com/DIYgod/pinky/internal/screen"
)

// render turns a gateway result into an MCP tool result. The text is for
// models: the first line is the status (or "error: <code>") with
// "key: value" details separated by " · ", then the message, then the screen
// in full or the lines that changed.
func render(res *gateway.Result) *sdk.CallToolResult {
	var b strings.Builder
	writeResult(&b, res, "")
	out := &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: strings.TrimRight(b.String(), "\n")}},
		IsError: res.IsError()}
	if res.Screenshot != nil {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, res.Screenshot, &jpeg.Options{Quality: 80}); err == nil {
			out.Content = append(out.Content, &sdk.ImageContent{Data: buf.Bytes(), MIMEType: "image/jpeg"})
		}
	}
	return out
}

// StatusLine is the first line of a result.
func StatusLine(res *gateway.Result) string {
	var parts []string
	if res.IsError() {
		parts = append(parts, "error: "+string(res.Error))
	} else {
		parts = append(parts, string(res.Status))
	}
	if res.Skipped {
		parts = append(parts, "skipped")
	}
	if res.DeviceName != "" && !res.IsError() {
		parts = append(parts, res.DeviceName)
	}
	if res.ApprovalID != "" {
		parts = append(parts, "approval_id: "+res.ApprovalID)
	}
	if res.Rule != "" {
		parts = append(parts, "rule: "+res.Rule)
	}
	if res.Decision != "" {
		parts = append(parts, "decision: "+res.Decision)
	}
	if res.Settle != "" {
		parts = append(parts, "settle: "+res.Settle)
	}
	if res.Matched != nil {
		parts = append(parts, fmt.Sprintf("matched: %v", *res.Matched))
	}
	if res.Holder != "" {
		parts = append(parts, "holder: "+res.Holder)
	}
	if res.Setup != "" {
		parts = append(parts, "setup: "+res.Setup)
	}
	if res.Scan != nil {
		parts = append(parts, fmt.Sprintf("pages: %d", res.Scan.Pages))
		parts = append(parts, "stop: "+res.Scan.Stop)
		parts = append(parts, fmt.Sprintf("complete: %v", res.Scan.Complete))
		if res.Scan.Truncated {
			parts = append(parts, "partial: true")
		}
	}
	if res.Flow != nil {
		parts = append(parts, "flow: "+res.Flow.Flow)
		parts = append(parts, "flow_status: "+string(res.Flow.Status))
		parts = append(parts, fmt.Sprintf("items: %d", len(res.Flow.Items)))
	}
	if !res.Full && res.Screen != nil && len(res.Diff) == 0 && len(res.Steps) == 0 && !res.Early {
		// After a read that settle_ms made early, the action may not have
		// shown yet: "no change" could make the agent repeat it.
		parts = append(parts, "no change")
	}
	return strings.Join(parts, " · ")
}

func writeResult(b *strings.Builder, res *gateway.Result, indent string) {
	line := func(s string) {
		for _, l := range strings.Split(s, "\n") {
			b.WriteString(indent)
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	line(StatusLine(res))
	if res.Note != "" {
		line(fmt.Sprintf("note: %q", res.Note))
	}
	if res.Message != "" {
		line(res.Message)
	}
	if res.Log != "" {
		line(res.Log)
	}
	if res.Task != "" {
		line("device: " + res.Device)
	}
	for _, f := range res.Saved {
		line(fmt.Sprintf("saved: %s · %s", f.Path, gateway.SizeText(f.Size)))
	}
	if res.ClipboardRead {
		if raw, err := json.Marshal(res.Clipboard); err == nil {
			line("clipboard: " + string(raw))
		}
	}
	if res.Flow != nil {
		if raw, err := json.Marshal(res.Flow); err == nil {
			line("flow: " + string(raw))
		}
	}
	for i, st := range res.Steps {
		b.WriteString(indent)
		fmt.Fprintf(b, "step %d: ", i+1)
		var sb strings.Builder
		writeResult(&sb, st, "")
		text := strings.TrimRight(sb.String(), "\n")
		first, rest, _ := strings.Cut(text, "\n")
		b.WriteString(first)
		b.WriteByte('\n')
		if rest != "" {
			line(indentLines(rest, "  "))
		}
	}
	if len(res.Steps) > 0 {
		return
	}
	if res.Folder != "" {
		line("folder: " + res.Folder)
		for _, f := range res.Files {
			line(fmt.Sprintf("%s · %s · %s · %s", f.Path, gateway.SizeText(f.Size), f.ModTime.Format("2006-01-02 15:04"), f.Where))
		}
	}
	if a := res.About; a != nil {
		aboutLines(a, line)
	}
	for _, sw := range res.Switches {
		switch {
		case sw.Unsupported != "":
			line(sw.Name + ": unsupported · " + sw.Unsupported)
		case sw.Changed:
			line(sw.Name + ": " + switchValue(sw.Value) + " (was " + switchValue(sw.Was) + ")")
		default:
			line(sw.Name + ": " + switchValue(sw.Value))
		}
	}
	if len(res.Apps) > 0 {
		for _, a := range res.Apps {
			l := a.Name
			if len(a.Aliases) > 0 {
				l += " · " + strings.Join(a.Aliases, " · ")
			}
			l += " (" + a.ID + ")"
			if a.System {
				l += " · system"
			}
			if a.CloneOf != nil {
				l += " · clone of " + a.CloneOf.Name
			}
			line(l)
		}
	}
	if res.Scan != nil {
		for _, page := range res.Scan.Sections {
			line(fmt.Sprintf("screen %d", page.Number))
			for _, content := range page.Lines {
				line("- " + content)
			}
		}
		if res.Scan.Continuation != "" {
			line("continuation: " + res.Scan.Continuation)
		}
	}
	switch {
	case res.Screen == nil:
	case res.Full:
		line(res.Screen.Render())
	case len(res.Diff) > 0:
		line(strings.Join(res.Diff, "\n"))
	}
	if res.IncludeMeta && res.Screen != nil {
		if raw, err := encodeScreenMeta(res.Screen); err == nil {
			line("meta: " + string(raw))
		}
	}
}

type metaApp struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type metaRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type metaElement struct {
	Ref    int      `json:"ref"`
	Role   string   `json:"role"`
	Label  string   `json:"label"`
	ID     string   `json:"id,omitempty"`
	Bounds metaRect `json:"bounds"`
	States []string `json:"states,omitempty"`
	Source string   `json:"source,omitempty"`
}

type metaPayload struct {
	Width    int           `json:"width"`
	Height   int           `json:"height"`
	App      metaApp       `json:"app"`
	Elements []metaElement `json:"elements"`
}

func encodeScreenMeta(s *screen.Screen) ([]byte, error) {
	els := make([]metaElement, 0, len(s.Elements))
	for _, e := range s.Elements {
		id := e.ID
		if e.Hidden {
			id = ""
		}
		els = append(els, metaElement{
			Ref:   e.Ref,
			Role:  e.Role,
			Label: e.Label,
			ID:    id,
			Bounds: metaRect{
				X: e.Bounds.X,
				Y: e.Bounds.Y,
				W: e.Bounds.W,
				H: e.Bounds.H,
			},
			States: e.States,
			Source: string(e.Source),
		})
	}
	return json.Marshal(metaPayload{
		Width:    s.Width,
		Height:   s.Height,
		App:      metaApp{ID: s.App.ID, Name: s.App.Name},
		Elements: els,
	})
}

// aboutLines are the phone in a phone_device read: "phone: Pixel 8 ·
// Android 16", "battery: 64%, charging", "storage: 87.7 GB free of 128 GB".
func aboutLines(a *gateway.PhoneAbout, line func(string)) {
	var parts []string
	for _, s := range []string{a.Model, a.OS} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) > 0 {
		line("phone: " + strings.Join(parts, " · "))
	}
	if b := a.Battery; b != nil {
		s := fmt.Sprintf("%d%%", b.Level)
		switch {
		case b.Charging:
			s += ", charging"
		case b.Full && b.Plugged:
			s += ", full, plugged in"
		case b.Plugged:
			s += ", plugged in, not charging"
		}
		if b.TempC > 0 {
			s += fmt.Sprintf(", %.0f °C", b.TempC)
		}
		line("battery: " + s)
	}
	if st := a.Storage; st != nil {
		line(fmt.Sprintf("storage: %s free of %s", gateway.StorageText(st.Free), gateway.StorageText(st.Total)))
	}
}

// switchValue is a switch's value in a phone_device result: none for no
// simulated location.
func switchValue(v string) string {
	if v == "" {
		return "none"
	}
	return v
}

func indentLines(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
