package protocol

import "testing"

func TestApprovalModeCanonicalFourTier(t *testing.T) {
	known := []struct {
		in   string
		want ApprovalMode
	}{
		{"plan", ApprovalModePlan},
		{" PLAN ", ApprovalModePlan},
		{"ask", ApprovalModeAsk},
		{"Ask", ApprovalModeAsk},
		{"auto", ApprovalModeAuto},
		{" AUTO ", ApprovalModeAuto},
		{"full-access", ApprovalModeFullAccess},
		{"FULL-ACCESS", ApprovalModeFullAccess},
	}
	for _, tc := range known {
		got, ok := KnownApprovalMode(tc.in)
		if !ok || got != tc.want {
			t.Errorf("KnownApprovalMode(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
		if norm := NormalizeApprovalMode(ApprovalMode(tc.in)); norm != tc.want {
			t.Errorf("NormalizeApprovalMode(%q) = %q, want %q", tc.in, norm, tc.want)
		}
	}

	unknown := []string{"", "default", "bypassPermissions", "acceptEdits", "yolo", "bogus"}
	for _, in := range unknown {
		if got, ok := KnownApprovalMode(in); ok || got != "" {
			t.Errorf("KnownApprovalMode(%q) = (%q, %v), want (\"\", false)", in, got, ok)
		}
		if norm := NormalizeApprovalMode(ApprovalMode(in)); norm != ApprovalModeAuto {
			t.Errorf("NormalizeApprovalMode(%q) = %q, want %q (Auto default)", in, norm, ApprovalModeAuto)
		}
	}

	if !IsFullAccessApproval(ApprovalModeFullAccess) || !IsFullAccessApproval(" FULL-ACCESS ") {
		t.Errorf("IsFullAccessApproval should be true for full-access")
	}
	for _, m := range []ApprovalMode{"", ApprovalModePlan, ApprovalModeAsk, ApprovalModeAuto, "unknown"} {
		if IsFullAccessApproval(m) {
			t.Errorf("IsFullAccessApproval(%q) = true, want false", m)
		}
	}

	if SandboxMaxRisk != 3 {
		t.Errorf("SandboxMaxRisk = %d, want 3 (allows Plan=1, Ask=2, Auto=3; blocks Full Access=4)", SandboxMaxRisk)
	}
}
