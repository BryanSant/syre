package stall

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// Stall handling settings (docs/design/stall-handling.md), with the autopilot and policy
// settings. Thresholds are minutes.
const (
	quietSetting        = "stall_quiet_minutes"
	interruptSetting    = "stall_interrupt_minutes"
	secondNoteSetting   = "stall_second_note_minutes"
	thirdNoteSetting    = "stall_third_note_minutes"
	orchestratorSetting = "stall_orchestrator_minutes"
	endSetting          = "stall_end_minutes"
	maxWaitSetting      = "stall_max_wait_minutes"
	noteUserSetting     = "stall_note_user_sessions"
)

// minuteSetting is one threshold with its default and bounds.
type minuteSetting struct {
	key           string
	def, min, max int
}

var minuteSettings = []minuteSetting{
	{quietSetting, 10, 1, 24 * 60},                // step 1: quiet this long → the first note
	{interruptSetting, 30, 2, 24 * 60},            // step 2: an inert command, the note unheard → interrupt
	{secondNoteSetting, 30, 1, 24 * 60},           // step 3: the second note this long after the first
	{thirdNoteSetting, 90, 1, 24 * 60},            // step 3: the third this long after the second
	{orchestratorSetting, 30, 1, 24 * 60},         // step 4: the Orchestrator this long after the third
	{endSetting, 30, 1, 24 * 60},                  // step 4: stalled ending this long after the Orchestrator
	{maxWaitSetting, 240, 10, maxWaitMinutes * 7}, // cap on declared waiting per attempt (automatic work)
}

// config is the effective ladder.
type config struct {
	quiet, interrupt, secondNote, thirdNote, orchestrator, end, maxWait time.Duration
	// noteUser sends notes to the user's own sessions too.
	noteUser bool
}

// MinuteEnv sets the length of one minute of the stall settings for `syre serve` (a Go
// duration such as "2s"): end-to-end suites run the stall ladder in seconds. Unset in
// every real install.
const MinuteEnv = "SYRE_STALL_MINUTE"

// Timings overrides the stall settings (tests: seconds instead of minutes;
// Service.SetTimings). Zero fields keep the setting.
type Timings struct {
	Quiet, Interrupt, SecondNote, ThirdNote, Orchestrator, End, MaxWait time.Duration
}

// settingMinutes returns a threshold from saved settings (the default when unset or out
// of bounds).
func settingMinutes(saved map[string]string, s minuteSetting) int {
	if v, err := strconv.Atoi(saved[s.key]); err == nil && v >= s.min && v <= s.max {
		return v
	}
	return s.def
}

// config reads the stall settings.
func (s *Service) config(ctx context.Context) config {
	saved, _ := s.store.GetAllSettings(ctx)
	m := func(key string) time.Duration {
		for _, ms := range minuteSettings {
			if ms.key == key {
				return time.Duration(settingMinutes(saved, ms)) * time.Minute
			}
		}
		return 0
	}
	if unit := s.minuteLen(); unit > 0 && unit < time.Minute {
		scale := func(d time.Duration) time.Duration { return d / time.Minute * unit }
		c := config{
			quiet: scale(m(quietSetting)), interrupt: scale(m(interruptSetting)),
			secondNote: scale(m(secondNoteSetting)), thirdNote: scale(m(thirdNoteSetting)),
			orchestrator: scale(m(orchestratorSetting)), end: scale(m(endSetting)), maxWait: scale(m(maxWaitSetting)),
			noteUser: saved[noteUserSetting] != "false",
		}
		return c
	}
	c := config{
		quiet: m(quietSetting), interrupt: m(interruptSetting),
		secondNote: m(secondNoteSetting), thirdNote: m(thirdNoteSetting),
		orchestrator: m(orchestratorSetting), end: m(endSetting), maxWait: m(maxWaitSetting),
		noteUser: saved[noteUserSetting] != "false",
	}
	s.mu.Lock()
	o := s.timings
	s.mu.Unlock()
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

// Settings is the stall ladder as the settings API shows and takes it (minutes).
type Settings struct {
	QuietMinutes        int  `json:"quiet_minutes"`
	InterruptMinutes    int  `json:"interrupt_minutes"`
	SecondNoteMinutes   int  `json:"second_note_minutes"`
	ThirdNoteMinutes    int  `json:"third_note_minutes"`
	OrchestratorMinutes int  `json:"orchestrator_minutes"`
	EndMinutes          int  `json:"end_minutes"`
	MaxWaitMinutes      int  `json:"max_wait_minutes"`
	NoteUserSessions    bool `json:"note_user_sessions"`
}

// SettingsFrom reads the stall settings for the settings API.
func SettingsFrom(saved map[string]string) Settings {
	g := func(key string) int {
		for _, s := range minuteSettings {
			if s.key == key {
				return settingMinutes(saved, s)
			}
		}
		return 0
	}
	return Settings{
		QuietMinutes: g(quietSetting), InterruptMinutes: g(interruptSetting),
		SecondNoteMinutes: g(secondNoteSetting), ThirdNoteMinutes: g(thirdNoteSetting),
		OrchestratorMinutes: g(orchestratorSetting), EndMinutes: g(endSetting),
		MaxWaitMinutes: g(maxWaitSetting), NoteUserSessions: saved[noteUserSetting] != "false",
	}
}

// ApplySettings validates a stall settings change into updates; an error says what is
// out of bounds.
func ApplySettings(u Settings, updates map[string]string) error {
	vals := map[string]int{
		quietSetting: u.QuietMinutes, interruptSetting: u.InterruptMinutes,
		secondNoteSetting: u.SecondNoteMinutes, thirdNoteSetting: u.ThirdNoteMinutes,
		orchestratorSetting: u.OrchestratorMinutes, endSetting: u.EndMinutes,
		maxWaitSetting: u.MaxWaitMinutes,
	}
	for _, s := range minuteSettings {
		v := vals[s.key]
		if v < s.min || v > s.max {
			return fmt.Errorf("stall %s must be %d to %d minutes", s.key, s.min, s.max)
		}
		updates[s.key] = strconv.Itoa(v)
	}
	if u.InterruptMinutes <= u.QuietMinutes {
		return fmt.Errorf("stall interrupt_minutes (%d) must be longer than quiet_minutes (%d)", u.InterruptMinutes, u.QuietMinutes)
	}
	updates[noteUserSetting] = strconv.FormatBool(u.NoteUserSessions)
	return nil
}
