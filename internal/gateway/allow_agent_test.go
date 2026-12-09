package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DIYgod/pinky/internal/policy"
)

func TestAllowedAgentFirstConnectAndPoliciesRemain(t *testing.T) {
	ctx := context.Background()
	g, dev := newTestGateway(t, func(o *Options) {
		o.TrustNewAgents = false
		o.AllowedAgents = []string{"tk-shop-erp-product-link", "tk-shop-erp-product-link (remote)"}
		o.MaxBlock = 30 * time.Millisecond
		if err := o.Policy.SetPreset(policy.PresetPayments); err != nil {
			t.Fatal(err)
		}
	})

	allowed := AgentInfo{Name: "tk-shop-erp-product-link", Client: "mcp 1.0"}
	s := g.OpenSession(allowed)
	res := s.Connect(ctx, ConnectRequest{Task: "Collect product link"})
	mustStatus(t, res, StatusSettled)
	if needs := g.Needs(); len(needs) != 0 {
		t.Fatalf("unexpected needs on allowed first connect: %+v", needs)
	}

	// Payment approval policy still applies.
	cart := toCart(t, s)
	place := ref(t, cart, "Place order · $12.80")
	payRes := tap(s, place)
	mustStatus(t, payRes, StatusPending)
	payNeed := waitNeed(t, g)
	if payNeed.Kind != NeedApproval || payNeed.Rule != "Payments" {
		t.Fatalf("expected Payments approval need, got %+v", payNeed)
	}
	if err := g.Decide(payNeed.ID, Deny, ""); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, s.Act(ctx, Call{ApprovalID: payRes.ApprovalID}, Action{Tool: "tap", Ref: place}), StatusDenied)

	// Blocked apps policy still applies.
	apps := s.Apps(ctx, AppsRequest{})
	for _, a := range apps.Apps {
		if strings.Contains(a.Name, "Wallet") {
			t.Fatalf("blocked app listed for allowed agent: %+v", apps.Apps)
		}
	}
	go func() {
		n := waitNeed(t, g)
		if !n.Unblock || n.Rule != "Finance apps" {
			t.Errorf("expected Finance apps unblock need, got %+v", n)
		}
		_ = g.Decide(n.ID, Deny, "")
	}()
	blkRes := s.Act(ctx, Call{}, Action{Tool: "launch", App: "com.google.android.apps.walletnfcrel"})
	mustStatus(t, blkRes, StatusDenied)
	if blkRes.Rule != "Finance apps" {
		t.Fatalf("expected Finance apps rule, got %q", blkRes.Rule)
	}

	// Credential typing guard still applies.
	dev.Show("account")
	obs := s.Observe(ctx, ObserveRequest{})
	credRes := s.Act(ctx, Call{}, Action{Tool: "type", Ref: ref(t, obs, "Password"), Text: "hunter2"})
	mustStatus(t, credRes, StatusBlocked)
	if credRes.Rule != policy.RuleCredentials {
		t.Fatalf("expected %s rule, got %q", policy.RuleCredentials, credRes.Rule)
	}

	s.Release(ctx, ReleaseRequest{})
	s.Close()

	// Remote-suffixed name also connects directly when in AllowedAgents.
	remote := AgentInfo{Name: "tk-shop-erp-product-link (remote)", Client: "mcp-http 1.0", Resume: true}
	sr := g.OpenSession(remote)
	defer sr.Close()
	mustStatus(t, sr.Connect(ctx, ConnectRequest{Task: "Remote collect"}), StatusSettled)
}

func TestUnlistedAgentStillPendingWithAllowedAgents(t *testing.T) {
	ctx := context.Background()
	g, _ := newTestGateway(t, func(o *Options) {
		o.TrustNewAgents = false
		o.AllowedAgents = []string{"tk-shop-erp-product-link"}
		o.MaxBlock = 30 * time.Millisecond
	})

	for _, name := range []string{"other-agent", "tk-shop-erp-product-link-extra"} {
		t.Run(name, func(t *testing.T) {
			s := g.OpenSession(AgentInfo{Name: name, Client: "other 1.0"})
			defer s.Close()
			res := s.Connect(ctx, ConnectRequest{Task: "Unlisted connect"})
			mustStatus(t, res, StatusPending)
			if res.Rule != "New agent" {
				t.Fatalf("expected New agent rule, got %q", res.Rule)
			}
			n := waitNeed(t, g)
			if n.Rule != "New agent" || !strings.Contains(n.Title, name) {
				t.Fatalf("expected New agent need for %q, got %+v", name, n)
			}
			if err := g.Decide(n.ID, Deny, ""); err != nil {
				t.Fatal(err)
			}
			mustStatus(t, s.Connect(ctx, ConnectRequest{Call: Call{ApprovalID: res.ApprovalID}, Task: "Unlisted connect"}), StatusDenied)
		})
	}
}
