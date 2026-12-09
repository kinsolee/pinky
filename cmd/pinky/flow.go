package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/DIYgod/pinky/internal/demo"
	"github.com/DIYgod/pinky/internal/driver"
	"github.com/DIYgod/pinky/internal/flow"
)

const flowUsage = `Usage: pinkyctl flow <name> [flags]

Runs a native automation flow directly against a connected phone without
starting the gateway or screen recording.

Flows:
  tiktok-shop-links    collect TikTok Shop product links for a keyword

Run "pinkyctl flow tiktok-shop-links --help" for flow flags.
`

const flowTikTokUsage = `Usage: pinkyctl flow tiktok-shop-links --keyword <text> [flags]

Collects TikTok Shop product links directly on a phone via JEV.

Flags:
  --serial <id>         exact device serial/id (optional if only one phone is online)
  --keyword <text>      search keyword (required)
  --count <1..10>       number of distinct products to collect (default 3)
  --time-budget <ms>    total time budget in milliseconds (default 360000)
  --max-steps <n>       maximum observation steps (default 60)
  --settle-ms <ms>      post-action settle wait in milliseconds (default 450)
  --run-dir <dir>       directory for flow artifacts (default temporary dir)
  --skip-ads            skip product cards labeled Ad/Sponsored
  --launch <mode>       app launch mode: restart, if-needed, never (default restart)
  --model <name>        optional JEV model override
  --fake                use scripted fake phones instead of real ones
  --json                print RunOutput JSON to stdout (diagnostics to stderr)
`

func runFlow(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, flowUsage)
		return &exitError{code: 2}
	}
	switch args[0] {
	case "help", "-h", "--help", "-help":
		fmt.Fprint(os.Stderr, flowUsage)
		return flag.ErrHelp
	case "tiktok-shop-links":
		return runFlowTikTokShopLinks(args[1:])
	default:
		if strings.HasPrefix(args[0], "-") {
			fmt.Fprintf(os.Stderr, "pinky flow: unexpected flag %q before flow name\n\n", args[0])
		} else {
			fmt.Fprintf(os.Stderr, "pinky flow: unknown flow %q\n\n", args[0])
		}
		fmt.Fprint(os.Stderr, flowUsage)
		return &exitError{code: 2}
	}
}

func runFlowTikTokShopLinks(args []string) error {
	fs := flag.NewFlagSet("pinky flow tiktok-shop-links", flag.ContinueOnError)
	serial := fs.String("serial", "", "device serial/id")
	keyword := fs.String("keyword", "", "search keyword")
	count := fs.Int("count", 3, "number of items to collect (1..10)")
	timeBudgetMS := fs.Int("time-budget", int(flow.DefaultTimeBudget.Milliseconds()), "time budget in milliseconds")
	maxSteps := fs.Int("max-steps", flow.DefaultMaxSteps, "max observation steps")
	settleMS := fs.Int("settle-ms", int(flow.DefaultSettleDelay.Milliseconds()), "settle wait in milliseconds")
	runDir := fs.String("run-dir", "", "output directory for report and screenshots")
	skipAds := fs.Bool("skip-ads", false, "skip Ad/Sponsored cards")
	launch := fs.String("launch", string(flow.LaunchRestart), "launch mode: restart, if-needed, never")
	model := fs.String("model", "", "optional JEV model override")
	fake := fs.Bool("fake", false, "use fake phones")
	asJSON := fs.Bool("json", false, "print RunOutput JSON to stdout")
	fs.Usage = func() { fmt.Fprint(fs.Output(), flowTikTokUsage) }

	if err := fs.Parse(args); err != nil {
		return flagError(err)
	}
	if fs.NArg() > 0 {
		if *asJSON {
			msg := fmt.Sprintf("unexpected argument %q: flags only", fs.Arg(0))
			writeFlowErrorJSON(os.Stdout, "tiktok-shop-links", strings.TrimSpace(*serial), msg)
			return &exitError{code: 2, err: errors.New(msg)}
		}
		return wordsUsageError(fs)
	}

	trimmedSerial := strings.TrimSpace(*serial)
	trimmedKeyword := strings.TrimSpace(*keyword)
	fail := func(code int, msg string) error {
		clean := flow.RedactSensitiveText(msg)
		if *asJSON {
			writeFlowErrorJSON(os.Stdout, "tiktok-shop-links", trimmedSerial, clean)
		}
		return &exitError{code: code, err: errors.New(clean)}
	}

	if trimmedKeyword == "" {
		return fail(2, "--keyword is required")
	}
	if *count < 1 || *count > 10 {
		return fail(2, fmt.Sprintf("--count must be between 1 and 10; got %d", *count))
	}
	if *timeBudgetMS <= 0 {
		return fail(2, fmt.Sprintf("--time-budget must be > 0; got %d", *timeBudgetMS))
	}
	if *maxSteps <= 0 {
		return fail(2, fmt.Sprintf("--max-steps must be > 0; got %d", *maxSteps))
	}
	if *settleMS < 0 {
		return fail(2, fmt.Sprintf("--settle-ms must be >= 0; got %d", *settleMS))
	}
	launchMode := flow.LaunchMode(strings.ToLower(strings.TrimSpace(*launch)))
	switch launchMode {
	case flow.LaunchRestart, flow.LaunchIfNeeded, flow.LaunchNever:
	default:
		return fail(2, fmt.Sprintf("--launch must be restart, if-needed, or never; got %q", *launch))
	}

	jevCfg := flow.JevConfigFromEnv()
	if m := strings.TrimSpace(*model); m != "" {
		jevCfg.Model = m
	}
	jevClient, err := flow.NewJevClient(jevCfg)
	if err != nil {
		return fail(1, err.Error())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	var providers []driver.Provider
	if *fake {
		providers, _ = demo.World()
	} else {
		providers = realProviders(log)
	}

	prov, info, err := findFlowDevice(ctx, providers, trimmedSerial, *fake)
	if err != nil {
		return fail(1, err.Error())
	}
	dev, err := prov.Open(ctx, info.ID)
	if err != nil {
		return fail(1, fmt.Sprintf("open device %s: %v", info.ID, err))
	}
	defer dev.Close()

	params := flow.DefaultTiktokShopLinksParams(trimmedKeyword)
	params.Count = *count
	params.SkipAds = *skipAds

	opts := flow.FlowOptions{
		Serial:      info.ID,
		PlaybookID:  "tiktok-shop-links",
		Device:      dev,
		Jev:         jevClient,
		MaxSteps:    *maxSteps,
		TimeBudget:  time.Duration(*timeBudgetMS) * time.Millisecond,
		SettleDelay: time.Duration(*settleMS) * time.Millisecond,
		LaunchMode:  launchMode,
		RunDir:      strings.TrimSpace(*runDir),
	}

	out, err := flow.RunTikTokShopLinks(ctx, opts, params)
	if err != nil {
		return fail(1, err.Error())
	}
	sanitizeRunOutput(out)

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return &exitError{code: 1, err: err}
		}
	} else {
		writeFlowHuman(os.Stdout, out)
	}
	if !out.Success {
		if *asJSON {
			return &exitError{code: 1}
		}
		return &exitError{code: 1, err: errors.New(out.Reason)}
	}
	return nil
}

func findFlowDevice(ctx context.Context, providers []driver.Provider, serial string, fake bool) (driver.Provider, driver.Info, error) {
	if len(providers) == 0 {
		return nil, driver.Info{}, errors.New("no device providers available")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var online []struct {
			prov driver.Provider
			info driver.Info
		}
		var matchedNonOnline *driver.Info
		var lastErr error

		for _, p := range providers {
			lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			infos, err := p.List(lctx)
			cancel()
			if err != nil {
				lastErr = err
				continue
			}
			for _, info := range infos {
				if serial != "" && info.ID == serial {
					if info.State == driver.StateOnline {
						return p, info, nil
					}
					cp := info
					matchedNonOnline = &cp
				}
				if info.State == driver.StateOnline {
					online = append(online, struct {
						prov driver.Provider
						info driver.Info
					}{prov: p, info: info})
				}
			}
		}

		if serial == "" {
			if len(online) == 1 {
				return online[0].prov, online[0].info, nil
			}
			if len(online) > 1 {
				ids := make([]string, len(online))
				for i, d := range online {
					ids[i] = d.info.ID
				}
				return nil, driver.Info{}, fmt.Errorf("multiple online devices (%s); pass --serial", strings.Join(ids, ", "))
			}
		}

		if fake || ctx.Err() != nil || !time.Now().Before(deadline) {
			if ctx.Err() != nil {
				return nil, driver.Info{}, ctx.Err()
			}
			if serial != "" {
				if matchedNonOnline != nil {
					return nil, driver.Info{}, fmt.Errorf("device %q is %s (%s)", serial, matchedNonOnline.State, matchedNonOnline.Detail)
				}
				return nil, driver.Info{}, fmt.Errorf("device %q not found", serial)
			}
			if lastErr != nil {
				return nil, driver.Info{}, fmt.Errorf("no online device found (%v)", lastErr)
			}
			return nil, driver.Info{}, errors.New("no online device found")
		}

		select {
		case <-ctx.Done():
			return nil, driver.Info{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func sanitizeRunOutput(out *flow.RunOutput) {
	if out == nil {
		return
	}
	out.Reason = flow.RedactSensitiveText(out.Reason)
	for i, v := range out.ClipboardReads {
		out.ClipboardReads[i] = flow.RedactSensitiveText(v)
	}
	if tr, ok := out.Result.(*flow.TiktokShopLinksResult); ok && tr != nil {
		for i, l := range tr.Links {
			tr.Links[i] = flow.RedactURL(l)
		}
		for i := range tr.Items {
			tr.Items[i].Link = flow.RedactURL(tr.Items[i].Link)
			tr.Items[i].FinalURL = flow.RedactURL(tr.Items[i].FinalURL)
		}
		for i := range tr.Unresolved {
			tr.Unresolved[i].Link = flow.RedactURL(tr.Unresolved[i].Link)
			tr.Unresolved[i].Reason = flow.RedactSensitiveText(tr.Unresolved[i].Reason)
		}
	}
}

func writeFlowErrorJSON(w io.Writer, playbook, serial, reason string) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	out := flow.RunOutput{
		Version:         1,
		Kind:            "playbook",
		Playbook:        playbook,
		Serial:          serial,
		Status:          flow.StatusError,
		Success:         false,
		Reason:          flow.RedactSensitiveText(reason),
		PID:             os.Getpid(),
		StartedAt:       now,
		UpdatedAt:       now,
		FinishedAt:      now,
		ClipboardReads:  []string{},
		AllowedPackages: []string{},
		ForbiddenTexts:  []string{},
		StepLog:         []flow.StepRecord{},
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

func writeFlowHuman(w io.Writer, out *flow.RunOutput) {
	fmt.Fprintf(w, "flow=%s serial=%s status=%s success=%v steps=%d duration_ms=%d\n",
		out.Playbook, out.Serial, out.Status, out.Success, out.Steps, out.DurationMs)
	if out.Reason != "" {
		fmt.Fprintf(w, "reason=%s\n", out.Reason)
	}
	if out.RunDir != "" {
		fmt.Fprintf(w, "run_dir=%s\n", out.RunDir)
	}
	if tr, ok := out.Result.(*flow.TiktokShopLinksResult); ok && tr != nil {
		for i, item := range tr.Items {
			fmt.Fprintf(w, "item[%d]: product_id=%s link=%s final_url=%s screenshot=%s\n",
				i+1, item.ProductID, item.Link, item.FinalURL, item.ProductScreenshot.File)
		}
	}
}
