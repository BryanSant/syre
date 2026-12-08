package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// Stall handling settings (docs/design/stall-handling.md), with the autopilot and policy
// settings. Thresholds are minutes.
const (
	stallQuietSetting        = "stall_quiet_minutes"
	stallInterruptSetting    = "stall_interrupt_minutes"
	stallSecondNoteSetting   = "stall_second_note_minutes"
	stallThirdNoteSetting    = "stall_third_note_minutes"
	stallOrchestratorSetting = "stall_orchestrator_minutes"
	stallEndSetting          = "stall_end_minutes"
	stallMaxWaitSetting      = "stall_max_wait_minutes"
	stallNoteUserSetting     = "stall_note_user_sessions"
)

// stallMinuteSetting is one threshold with its default and bounds.
type stallMinuteSetting struct {
	key           string
	def, min, max int
}

var stallMinuteSettings = []stallMinuteSetting{
	{stallQuietSetting, 10, 1, 24 * 60},                // step 1: quiet this long → the first note
	{stallInterruptSetting, 30, 2, 24 * 60},            // step 2: an inert command, the note unheard → interrupt
	{stallSecondNoteSetting, 30, 1, 24 * 60},           // step 3: the second note this long after the first
	{stallThirdNoteSetting, 90, 1, 24 * 60},            // step 3: the third this long after the second
	{stallOrchestratorSetting, 30, 1, 24 * 60},         // step 4: the Orchestrator this long after the third
	{stallEndSetting, 30, 1, 24 * 60},                  // step 4: stalled ending this long after the Orchestrator
	{stallMaxWaitSetting, 240, 10, maxWaitMinutes * 7}, // cap on declared waiting per attempt (automatic work)
}

// stallConfig is the effective ladder.
type stallConfig struct {
	quiet, interrupt, secondNote, thirdNote, orchestrator, end, maxWait time.Duration
	// noteUser sends notes to the user's own sessions too.
	noteUser bool
}

// StallMinuteEnv sets Hub.StallMinute for `syre serve` (a Go duration such as "2s"):
// end-to-end suites run the stall ladder in seconds. Unset in every real install.
const StallMinuteEnv = "SYRE_STALL_MINUTE"

// StallTimings overrides the stall settings (tests: seconds instead of minutes;
// stallMonitor.timings). Zero fields keep the setting.
type StallTimings struct {
	Quiet, Interrupt, SecondNote, ThirdNote, Orchestrator, End, MaxWait time.Duration
}

// stallSettingMinutes returns a threshold from saved settings (the default when unset or
// out of bounds).
func stallSettingMinutes(saved map[string]string, s stallMinuteSetting) int {
	if v, err := strconv.Atoi(saved[s.key]); err == nil && v >= s.min && v <= s.max {
		return v
	}
	return s.def
}

// stallConfig reads the stall settings.
func (h *Hub) stallConfig(ctx context.Context) stallConfig {
	saved, _ := h.store.GetAllSettings(ctx)
	m := func(key string) time.Duration {
		for _, s := range stallMinuteSettings {
			if s.key == key {
				return time.Duration(stallSettingMinutes(saved, s)) * time.Minute
			}
		}
		return 0
	}
	if unit := h.StallMinute; unit > 0 && unit < time.Minute {
		scale := func(d time.Duration) time.Duration { return d / time.Minute * unit }
		c := stallConfig{
			quiet: scale(m(stallQuietSetting)), interrupt: scale(m(stallInterruptSetting)),
			secondNote: scale(m(stallSecondNoteSetting)), thirdNote: scale(m(stallThirdNoteSetting)),
			orchestrator: scale(m(stallOrchestratorSetting)), end: scale(m(stallEndSetting)), maxWait: scale(m(stallMaxWaitSetting)),
			noteUser: saved[stallNoteUserSetting] != "false",
		}
		return c
	}
	c := stallConfig{
		quiet: m(stallQuietSetting), interrupt: m(stallInterruptSetting),
		secondNote: m(stallSecondNoteSetting), thirdNote: m(stallThirdNoteSetting),
		orchestrator: m(stallOrchestratorSetting), end: m(stallEndSetting), maxWait: m(stallMaxWaitSetting),
		noteUser: saved[stallNoteUserSetting] != "false",
	}
	h.stalls.mu.Lock()
	o := h.stalls.timings
	h.stalls.mu.Unlock()
	for _, p := range []struct {
		dst *time.Duration
		v   time.Duration
	}{{&c.quiet, o.Quiet}, {&c.interrupt, o.Interrupt}, {&c.secondNote, o.SecondNote}, {&c.thirdNote, o.ThirdNote},
		{&c.orchestrator, o.Orchestrator}, {&c.end, o.End}, {&c.maxWait, o.MaxWait}} {
		if p.v > 0 {
			*p.dst = p.v
		}
	}
	return c
}

// StallSettings is the stall ladder as the settings API shows and takes it (minutes).
type StallSettings struct {
	QuietMinutes        int  `json:"quiet_minutes"`
	InterruptMinutes    int  `json:"interrupt_minutes"`
	SecondNoteMinutes   int  `json:"second_note_minutes"`
	ThirdNoteMinutes    int  `json:"third_note_minutes"`
	OrchestratorMinutes int  `json:"orchestrator_minutes"`
	EndMinutes          int  `json:"end_minutes"`
	MaxWaitMinutes      int  `json:"max_wait_minutes"`
	NoteUserSessions    bool `json:"note_user_sessions"`
}

// stallSettingsFrom reads the stall settings for the settings API.
func stallSettingsFrom(saved map[string]string) StallSettings {
	g := func(key string) int {
		for _, s := range stallMinuteSettings {
			if s.key == key {
				return stallSettingMinutes(saved, s)
			}
		}
		return 0
	}
	return StallSettings{
		QuietMinutes: g(stallQuietSetting), InterruptMinutes: g(stallInterruptSetting),
		SecondNoteMinutes: g(stallSecondNoteSetting), ThirdNoteMinutes: g(stallThirdNoteSetting),
		OrchestratorMinutes: g(stallOrchestratorSetting), EndMinutes: g(stallEndSetting),
		MaxWaitMinutes: g(stallMaxWaitSetting), NoteUserSessions: saved[stallNoteUserSetting] != "false",
	}
}

// applyStallSettings validates a stall settings change into updates.
func applyStallSettings(u StallSettings, updates map[string]string) error {
	vals := map[string]int{
		stallQuietSetting: u.QuietMinutes, stallInterruptSetting: u.InterruptMinutes,
		stallSecondNoteSetting: u.SecondNoteMinutes, stallThirdNoteSetting: u.ThirdNoteMinutes,
		stallOrchestratorSetting: u.OrchestratorMinutes, stallEndSetting: u.EndMinutes,
		stallMaxWaitSetting: u.MaxWaitMinutes,
	}
	for _, s := range stallMinuteSettings {
		v := vals[s.key]
		if v < s.min || v > s.max {
			return errInvalidSettings{fmt.Errorf("stall %s must be %d to %d minutes", s.key, s.min, s.max)}
		}
		updates[s.key] = strconv.Itoa(v)
	}
	if u.InterruptMinutes <= u.QuietMinutes {
		return errInvalidSettings{fmt.Errorf("stall interrupt_minutes (%d) must be longer than quiet_minutes (%d)", u.InterruptMinutes, u.QuietMinutes)}
	}
	updates[stallNoteUserSetting] = strconv.FormatBool(u.NoteUserSessions)
	return nil
}
