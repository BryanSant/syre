package firewall

import "testing"

func TestParseWindowsFirewallStatus(t *testing.T) {
	profilesOn := `
Domain Profile Settings:
----------------------------------------------------------------------
State                                 ON

Private Profile Settings:
----------------------------------------------------------------------
State                                 ON
`
	profilesOff := `
Private Profile Settings:
State                                 OFF
`
	allowedRule := `
Rule Name:                            Syre Hub (TCP 8420)
----------------------------------------------------------------------
Enabled:                              Yes
Direction:                            In
Profiles:                             Private
Action:                               Allow
`
	disabledRule := `
Rule Name:                            Syre Hub (TCP 8420)
Enabled:                              No
Action:                               Allow
`

	if st := parseWindowsFirewallStatus("", profilesOff, 8420, "C:\\syre.exe"); st.State != StateInactive {
		t.Fatalf("all off: got %+v", st)
	}
	if st := parseWindowsFirewallStatus("No rules match the specified criteria.", profilesOn, 8420, "C:\\syre.exe"); st.State != StateBlocked || st.OpenCommand == "" {
		t.Fatalf("missing rule: got %+v", st)
	}
	if st := parseWindowsFirewallStatus(allowedRule, profilesOn, 8420, "C:\\syre.exe"); st.State != StateAllowed || st.OpenCommand != "" {
		t.Fatalf("allowed rule: got %+v", st)
	}
	if st := parseWindowsFirewallStatus(disabledRule, profilesOn, 8420, "C:\\syre.exe"); st.State != StateBlocked {
		t.Fatalf("disabled rule: got %+v", st)
	}
}

func TestParseDarwinFirewallStatus(t *testing.T) {
	if st := parseDarwinFirewallStatus("Firewall is disabled. (State = 0)", "", 8420, "/usr/local/bin/syre"); st.State != StateInactive {
		t.Fatalf("disabled: got %+v", st)
	}
	listAllowed := "1 : /usr/local/bin/syre \n\t (Allow incoming connections)\n"
	if st := parseDarwinFirewallStatus("Firewall is enabled. (State = 1)", listAllowed, 8420, "/usr/local/bin/syre"); st.State != StateAllowed {
		t.Fatalf("multiline allowed: got %+v", st)
	}
	singleLine := "/usr/local/bin/syre (Allow incoming connections)\n"
	if st := parseDarwinFirewallStatus("Firewall is enabled. (State = 1)", singleLine, 8420, "/usr/local/bin/syre"); st.State != StateAllowed {
		t.Fatalf("allowed: got %+v", st)
	}
	if st := parseDarwinFirewallStatus("Firewall is enabled. (State = 1)", "", 8420, "/usr/local/bin/syre"); st.State != StateBlocked {
		t.Fatalf("blocked: got %+v", st)
	}
}

func TestParseUFWStatus(t *testing.T) {
	if st := parseUFWStatus("Status: inactive\n", 8420); st.State != StateInactive {
		t.Fatalf("inactive: got %+v", st)
	}
	activeAllowed := "Status: active\n\nTo                         Action      From\n--                         ------      ----\n8420/tcp                   ALLOW       Anywhere\n"
	if st := parseUFWStatus(activeAllowed, 8420); st.State != StateAllowed {
		t.Fatalf("allowed: got %+v", st)
	}
	activeBlocked := "Status: active\n\n22/tcp                     ALLOW       Anywhere\n"
	if st := parseUFWStatus(activeBlocked, 8420); st.State != StateBlocked || st.OpenCommand != "sudo ufw allow 8420/tcp" {
		t.Fatalf("blocked: got %+v", st)
	}
}

func TestParseFirewalldStatus(t *testing.T) {
	if st := parseFirewalldStatus("not running\n", "", 8420); st.State != StateInactive {
		t.Fatalf("not running: got %+v", st)
	}
	if st := parseFirewalldStatus("running\n", "80/tcp 8420/tcp\n", 8420); st.State != StateAllowed {
		t.Fatalf("allowed: got %+v", st)
	}
	if st := parseFirewalldStatus("running\n", "80/tcp\n", 8420); st.State != StateBlocked || st.OpenCommand == "" {
		t.Fatalf("blocked: got %+v", st)
	}
}
