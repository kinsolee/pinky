package main

import (
	"slices"
	"testing"
)

func TestExpandAllowedAgents(t *testing.T) {
	got := expandAllowedAgents([]string{"tk-shop-erp-product-link", "  pinky-accept-probe  ", ""})
	want := []string{
		"tk-shop-erp-product-link",
		"tk-shop-erp-product-link (remote)",
		"Tk Shop Erp Product Link",
		"Tk Shop Erp Product Link (remote)",
		"pinky-accept-probe",
		"pinky-accept-probe (remote)",
		"Pinky Accept Probe",
		"Pinky Accept Probe (remote)",
	}

	seen := make(map[string]int, len(got))
	for _, item := range got {
		if item == "" {
			t.Fatalf("expandAllowedAgents returned empty string in %v", got)
		}
		seen[item]++
		if seen[item] > 1 {
			t.Fatalf("expandAllowedAgents returned duplicate %q in %v", item, got)
		}
	}

	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Fatalf("expandAllowedAgents missing %q in %v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("expandAllowedAgents = %v (len %d), want %v (len %d)", got, len(got), want, len(want))
	}

	// Duplicate / already-display-cased input produces no duplicates.
	dedup := expandAllowedAgents([]string{"Tk Shop Erp Product Link", "tk-shop-erp-product-link", "Tk Shop Erp Product Link"})
	if len(dedup) != 4 {
		t.Fatalf("expandAllowedAgents dedup = %v (len %d), want 4 entries", dedup, len(dedup))
	}
}
