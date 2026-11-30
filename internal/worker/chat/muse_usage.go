package chat

// Muse plan usage (SYR-8P9MJ) from `muse usage --json` ("no model turn"): the 5-hour-class
// window and the rolling weekly block, as percent used. Muse owns its login (the account's
// MUSE_AUTH_PATH / keychain); Syre never reads or refreshes a token. The numbers are
// point-in-time ("last observed" by Muse), not a live poll.
//
// Checked on Muse Code 1.4.25: with nothing observed the CLI prints
// {"allowance":null,"hint":null,"reason":"no_allowance","schemaVersion":1}. The populated
// "allowance" member is taken to be the MSP SubscriptionUsage object
// (docs/research/vendor-balances.md): {observedAtMs, tier, window{usedPercent, resetsAtMs,
// windowDurationMins}, weekly{usedPercent, resetsAtMs}}. The populated form was not seen
// live (the signed-in host had nothing observed), so parseMuseUsage also takes that object
// bare.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

type museUsageBlock struct {
	UsedPercent *float64 `json:"usedPercent"`
	ResetsAtMs  int64    `json:"resetsAtMs"`
}

type museSubscription struct {
	ObservedAtMs int64  `json:"observedAtMs"`
	Tier         string `json:"tier"`
	TierName     string `json:"tierName"`
	Window       *struct {
		museUsageBlock
		WindowDurationMins int `json:"windowDurationMins"`
	} `json:"window"`
	Weekly *museUsageBlock `json:"weekly"`
}

type museUsageOut struct {
	Allowance *museSubscription `json:"allowance"`
	Reason    string            `json:"reason"`
	Hint      string            `json:"hint"`
	museSubscription
}

// museUsage runs `muse usage --json` with the account's env. "Not signed in" and "nothing
// observed yet" are notes, not errors.
func museUsage(ctx context.Context, acct Account) acpUsage {
	bin := cmpOrString(acct.Binary, "muse")
	args := append(append([]string(nil), acct.ArgsPrefix...), "usage", "--json")
	out, errOut, code, err := RunQuickBoth(ctx, "", bin, args, acct.Env, 10*time.Second)
	if err != nil {
		return acpUsage{Err: errors.New("muse usage did not run")}
	}
	u, perr := parseMuseUsage([]byte(out))
	if perr != nil {
		combined := strings.ToLower(out + "\n" + errOut)
		if code != 0 && (strings.Contains(combined, "not logged in") || strings.Contains(combined, "muse login")) {
			return acpUsage{Note: "Not signed in to Muse"}
		}
		return acpUsage{Err: perr}
	}
	return u
}

func parseMuseUsage(raw []byte) (acpUsage, error) {
	var o museUsageOut
	if err := unmarshal([]byte(strings.TrimSpace(string(raw))), &o); err != nil {
		return acpUsage{}, errors.New("muse usage output is not JSON")
	}
	sub := o.Allowance
	if sub == nil && (o.Window != nil || o.Weekly != nil) {
		sub = &o.museSubscription
	}
	if sub == nil {
		switch o.Reason {
		case "":
			return acpUsage{Note: "Muse has not reported usage yet"}, nil
		case "no_allowance":
			return acpUsage{Note: "No subscription allowance on this Muse account"}, nil
		case "api_key":
			return acpUsage{Note: "API-key Muse accounts have no subscription allowance"}, nil
		case "not_logged_in", "logged_out", "unauthenticated":
			return acpUsage{Note: "Not signed in to Muse"}, nil
		}
		return acpUsage{Note: cmpOrString(o.Hint, "Muse reported no usage: "+o.Reason)}, nil
	}
	u := acpUsage{Plan: cmpOrString(sub.TierName, sub.Tier)}
	add := func(window string, b museUsageBlock) {
		if b.UsedPercent == nil {
			return
		}
		pct := min(max(*b.UsedPercent, 0), 100)
		rl := protocol.AgentRateLimit{Window: window, UsedPercent: pct, State: claudePercentState(pct)}
		if b.ResetsAtMs > 0 {
			t := time.UnixMilli(b.ResetsAtMs).UTC()
			rl.ResetsAt = &t
		}
		u.Windows = append(u.Windows, rl)
	}
	if sub.Window != nil {
		add("five_hour", sub.Window.museUsageBlock)
	}
	if sub.Weekly != nil {
		add("seven_day", *sub.Weekly)
	}
	if len(u.Windows) == 0 {
		u.Note = "Muse reported no usage windows"
	}
	return u, nil
}
