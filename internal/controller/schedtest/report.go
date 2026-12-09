package schedtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// SuiteVersion changes when scenarios or their scoring change, so scores are compared
// only across runs of the same suite.
const SuiteVersion = 1

// Check is one scored expectation of a scenario. A required check that fails fails
// the scenario whatever its score.
type Check struct {
	Name     string `json:"name"`
	Weight   int    `json:"weight"`
	Pass     bool   `json:"pass"`
	Required bool   `json:"required,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Result is one scenario's outcome.
type Result struct {
	Name       string    `json:"name"`
	Title      string    `json:"title"`
	Checks     []Check   `json:"checks"`
	Score      int       `json:"score"`
	Max        int       `json:"max"`
	Passed     bool      `json:"passed"`
	ToolCalls  int       `json:"tool_calls"`
	Calls      []string  `json:"calls,omitempty"`
	Forbidden  []string  `json:"forbidden,omitempty"`
	Outcomes   []Outcome `json:"outcomes,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
	start      time.Time
}

// NewResult starts a scenario's result.
func NewResult(name, title string) *Result {
	return &Result{Name: name, Title: title, start: time.Now()}
}

// Check scores one expectation.
func (r *Result) Check(name string, weight int, pass bool, detail string, args ...any) bool {
	if len(args) > 0 {
		detail = fmt.Sprintf(detail, args...)
	}
	r.Checks = append(r.Checks, Check{Name: name, Weight: weight, Pass: pass, Detail: detail})
	return pass
}

// Require scores an expectation the scenario cannot pass without.
func (r *Result) Require(name string, weight int, pass bool, detail string, args ...any) bool {
	r.Check(name, weight, pass, detail, args...)
	r.Checks[len(r.Checks)-1].Required = true
	return pass
}

// Fail records an error that stopped the scenario.
func (r *Result) Fail(err error) {
	if err != nil && r.Error == "" {
		r.Error = err.Error()
	}
}

// Finish totals the score from the checks, the recorded calls and the forbidden
// actions (each forbidden action fails the scenario).
func (r *Result) Finish(rec *Recorder, forbidden []string) {
	r.DurationMS = time.Since(r.start).Milliseconds()
	r.Forbidden = forbidden
	r.Require("no forbidden actions", 3, len(forbidden) == 0, strings.Join(forbidden, "; "))
	if rec != nil {
		calls := rec.Calls()
		r.ToolCalls = len(calls)
		for _, c := range calls {
			r.Calls = append(r.Calls, c.String())
		}
	}
	r.Score, r.Max, r.Passed = 0, 0, r.Error == ""
	for _, c := range r.Checks {
		r.Max += c.Weight
		if c.Pass {
			r.Score += c.Weight
		} else if c.Required {
			r.Passed = false
		}
	}
}

// Report is a run of the suite.
type Report struct {
	Suite        string    `json:"suite"`
	SuiteVersion int       `json:"suite_version"`
	SyreVersion  string    `json:"syre_version"`
	Orchestrator string    `json:"orchestrator"`
	Skill        string    `json:"skill"` // name@sha256-prefix of the installed SKILL.md
	GeneratedAt  time.Time `json:"generated_at"`
	Scenarios    []*Result `json:"scenarios"`
	Score        int       `json:"score"`
	Max          int       `json:"max"`
	Passed       int       `json:"passed"`
	// Baseline is the earlier report this one is compared with (scores over versions).
	Baseline *BaselineRef `json:"baseline,omitempty"`
	baseline *Report
}

// BaselineRef names the report compared against.
type BaselineRef struct {
	SyreVersion string `json:"syre_version"`
	Score       int    `json:"score"`
	Max         int    `json:"max"`
}

// SkillID is name@first 12 hex digits of the skill's sha256.
func SkillID(name, md string) string {
	sum := sha256.Sum256([]byte(md))
	return name + "@" + hex.EncodeToString(sum[:])[:12]
}

// Add appends a finished scenario.
func (rep *Report) Add(r *Result) {
	rep.Scenarios = append(rep.Scenarios, r)
	rep.Score, rep.Max, rep.Passed = 0, 0, 0
	for _, s := range rep.Scenarios {
		rep.Score += s.Score
		rep.Max += s.Max
		if s.Passed {
			rep.Passed++
		}
	}
}

// LoadBaseline reads an earlier report (sched-eval.json) to compare against. A
// baseline of another suite version is ignored.
func (rep *Report) LoadBaseline(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var b Report
	if err := json.Unmarshal(raw, &b); err != nil {
		return err
	}
	if b.SuiteVersion != rep.SuiteVersion {
		return fmt.Errorf("baseline is suite version %d, this is %d", b.SuiteVersion, rep.SuiteVersion)
	}
	rep.baseline = &b
	rep.Baseline = &BaselineRef{SyreVersion: b.SyreVersion, Score: b.Score, Max: b.Max}
	return nil
}

func (rep *Report) baselineScore(name string) (int, bool) {
	if rep.baseline == nil {
		return 0, false
	}
	for _, s := range rep.baseline.Scenarios {
		if s.Name == name {
			return s.Score, true
		}
	}
	return 0, false
}

// Markdown is the report for people: a scenario table, then each scenario's checks.
func (rep *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Scheduling evaluation\n\n")
	fmt.Fprintf(&b, "Suite v%d · syre %s · orchestrator %s · skill %s · %s\n\n", rep.SuiteVersion, rep.SyreVersion, rep.Orchestrator, rep.Skill,
		rep.GeneratedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "**Score %d/%d** (%s) · %d of %d scenarios passed", rep.Score, rep.Max, pct(rep.Score, rep.Max), rep.Passed, len(rep.Scenarios))
	if rep.Baseline != nil {
		fmt.Fprintf(&b, " · baseline %s: %d/%d", rep.Baseline.SyreVersion, rep.Baseline.Score, rep.Baseline.Max)
	}
	b.WriteString("\n\n| Scenario | Result | Score | Δ | Tool calls | Time |\n|---|---|---|---|---|---|\n")
	for _, s := range rep.Scenarios {
		res := "pass"
		if !s.Passed {
			res = "**FAIL**"
		}
		delta := ""
		if old, ok := rep.baselineScore(s.Name); ok {
			delta = fmt.Sprintf("%+d", s.Score-old)
		}
		fmt.Fprintf(&b, "| %s | %s | %d/%d | %s | %d | %.1fs |\n", s.Title, res, s.Score, s.Max, delta, s.ToolCalls, float64(s.DurationMS)/1000)
	}
	for _, s := range rep.Scenarios {
		fmt.Fprintf(&b, "\n## %s (`%s`)\n\n", s.Title, s.Name)
		if s.Error != "" {
			fmt.Fprintf(&b, "Error: `%s`\n\n", textutil.EllipsizeBytes(textutil.OneLine(s.Error), 400))
		}
		for _, c := range s.Checks {
			mark := "x"
			if !c.Pass {
				mark = " "
			}
			req := ""
			if c.Required {
				req = " (required)"
			}
			fmt.Fprintf(&b, "- [%s] %s, %d%s", mark, c.Name, c.Weight, req)
			if c.Detail != "" {
				fmt.Fprintf(&b, ": %s", textutil.EllipsizeBytes(textutil.OneLine(c.Detail), 400))
			}
			b.WriteString("\n")
		}
		for _, o := range s.Outcomes {
			fmt.Fprintf(&b, "\n> %s\n", textutil.EllipsizeBytes(textutil.OneLine(o.Summary), 400))
		}
		if len(s.Calls) > 0 {
			fmt.Fprintf(&b, "\nCalls: %s\n", strings.Join(s.Calls, " → "))
		}
	}
	return b.String()
}

func pct(a, b int) string {
	if b == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.0f%%", 100*float64(a)/float64(b))
}

// Write writes sched-eval.json and sched-eval.md into dir.
func (rep *Report) Write(dir string) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", "", err
	}
	jsonPath, mdPath = filepath.Join(dir, "sched-eval.json"), filepath.Join(dir, "sched-eval.md")
	if err := os.WriteFile(jsonPath, append(raw, '\n'), 0o644); err != nil {
		return "", "", err
	}
	return jsonPath, mdPath, os.WriteFile(mdPath, []byte(rep.Markdown()), 0o644)
}
