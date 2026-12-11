package question

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// The classifier over a corpus (`syre prose-corpus --replay … --classify-cmd …`): the
// pipeline the hub runs (the pre-filter, the prompt, the model call, the validation and
// the merge with the detector's reading) over every row, with the model call supplied
// by the caller, so it runs without a hub. docs/design/agent-chat.md, "Measuring the
// prose detector".

// CorpusClassification is what the classifier pipeline did with a row.
type CorpusClassification struct {
	// Why and Signal say why the pre-filter sent the row to the model.
	Why    string `json:"why"`
	Signal string `json:"signal,omitempty"`
	// Called is false for a row past the cap on model calls: nothing is known of it.
	Called bool  `json:"called"`
	Millis int64 `json:"millis,omitzero"`
	// Error is a failed call; Reject the check a returned answer failed.
	Error  string `json:"error,omitempty"`
	Reject string `json:"reject,omitempty"`
	// IsAsk and Reason are the validated answer's.
	IsAsk  bool   `json:"is_ask,omitzero"`
	Reason string `json:"reason,omitempty"`
	// After is the reading of the row once the answer is applied: the detector's own
	// when the answer was not used.
	After CorpusDetection `json:"after"`
}

// CorpusModelCall is a model call of a corpus run: the prompt in, the raw answer and how
// long the model took out (a cached answer reports the time of the call that made it).
type CorpusModelCall func(ctx context.Context, system, user string) (raw string, took time.Duration, err error)

// CorpusClassifyOptions is how ClassifyProseCorpus runs.
type CorpusClassifyOptions struct {
	// Call is the model call.
	Call CorpusModelCall
	// MaxCalls caps the rows sent to the model (0: no cap). When more rows pass the
	// pre-filter, a sample is taken by a hash of each row's tail.
	MaxCalls int
	// Parallel is how many calls run at once (at least 1).
	Parallel int
	// Progress, when set, is told after each call how many are done of how many.
	Progress func(done, total int)
}

// ClassifyProseCorpus runs the classifier pipeline over rows, whose Detector is this
// build's (ReplayProseCorpus), and records the outcome on each row the pre-filter
// passes (CorpusRow.Classifier; nil on the others).
func ClassifyProseCorpus(ctx context.Context, rows []CorpusRow, o CorpusClassifyOptions) {
	type job struct {
		row  int
		plan proseClassifyPlan
		det  *proseMatch
	}
	var jobs []job
	for i := range rows {
		rows[i].Classifier = nil
		m, matched := detectProseQuestion(rows[i].Tail)
		plan, call := planProseClassification(rows[i].Tail, m, matched)
		if !call {
			continue
		}
		j := job{row: i, plan: plan}
		if matched {
			j.det = &m
		}
		rows[i].Classifier = &CorpusClassification{Why: string(plan.Why), Signal: plan.Signal, After: rows[i].Detector}
		jobs = append(jobs, j)
	}
	if o.MaxCalls > 0 && len(jobs) > o.MaxCalls {
		// A sample that does not depend on the order of the files.
		slices.SortStableFunc(jobs, func(a, b job) int {
			ha, hb := sha256.Sum256([]byte(a.plan.Tail)), sha256.Sum256([]byte(b.plan.Tail))
			return slices.Compare(ha[:], hb[:])
		})
		jobs = jobs[:o.MaxCalls]
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
	)
	sem := make(chan struct{}, max(o.Parallel, 1))
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out := rows[j.row].Classifier
			out.Called = true
			c, err := classifyProseTail(ctx, j.plan, func(ctx context.Context, system, user string) (string, error) {
				raw, took, err := o.Call(ctx, system, user)
				out.Millis = took.Milliseconds()
				return raw, err
			})
			switch check := proseRejectCheck(err); {
			case check != "":
				out.Reject = check
			case err != nil:
				out.Error = err.Error()
			default:
				out.IsAsk, out.Reason = c.IsAsk, c.Reason
				if m, ok := proseClassifiedMatch(j.plan, j.det, c); ok {
					out.After = corpusDetection(m)
				}
			}
			mu.Lock()
			done++
			if o.Progress != nil {
				o.Progress(done, len(jobs))
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
}

// AfterClassifier is rows with each row's detection replaced by the classifier
// pipeline's reading of it, for SummarizeProseCorpus.
func AfterClassifier(rows []CorpusRow) []CorpusRow {
	out := slices.Clone(rows)
	for i := range out {
		if c := out[i].Classifier; c != nil {
			out[i].Detector = c.After
		}
	}
	return out
}

// CorpusClassifySummary is the classifier pipeline measured over a corpus.
type CorpusClassifySummary struct {
	Rows int
	// Gated counts the rows the pre-filter sends to the model, by why ("open", or
	// "signal:<name>"); Called those of them the model was called for (the rest were past
	// the cap).
	Gated, Called int
	ByWhy         map[string]*CorpusWhyStats
	// Errors are failed calls; Rejects answers that failed a check, by check.
	Errors  int
	Rejects map[string]int
	// NotAsk counts validated answers that say the tail asks nothing; Raised the cards
	// the classifier raised where the detector had none; Upgraded the open asks it gave
	// another shape (by shape); Agreed those it left open.
	NotAsk, Raised, Agreed int
	Upgraded               map[ProseShape]int
	RaisedShapes           map[ProseShape]int
	// Elevated counts, of the rows with a card after the classifier, those with
	// elevated stakes.
	Cards, Elevated int
	// MedianMillis and P95Millis are the calls' latency.
	MedianMillis, P95Millis int64
}

// CorpusWhyStats is how the rows sent to the model for one reason fared.
type CorpusWhyStats struct {
	Gated, Called, Asks int
	// LabelledAsk and LabelledNotAsk count the called rows the classifier made or kept
	// a card for whose weak label says the agent was, or was not, asking.
	LabelledAsk, LabelledNotAsk int
}

// SummarizeProseClassifier measures the classifier outcomes recorded on rows.
func SummarizeProseClassifier(rows []CorpusRow) CorpusClassifySummary {
	sum := CorpusClassifySummary{
		Rows: len(rows), ByWhy: map[string]*CorpusWhyStats{}, Rejects: map[string]int{},
		Upgraded: map[ProseShape]int{}, RaisedShapes: map[ProseShape]int{},
	}
	var millis []int64
	for _, r := range rows {
		c := r.Classifier
		after := r.Detector
		if c != nil {
			after = c.After
		}
		if after.Matched {
			sum.Cards++
			if after.Stakes == ProseStakesElevated {
				sum.Elevated++
			}
		}
		if c == nil {
			continue
		}
		why := c.Why
		if c.Signal != "" {
			why += ":" + c.Signal
		}
		ws := sum.ByWhy[why]
		if ws == nil {
			ws = &CorpusWhyStats{}
			sum.ByWhy[why] = ws
		}
		sum.Gated++
		ws.Gated++
		if !c.Called {
			continue
		}
		sum.Called++
		ws.Called++
		millis = append(millis, c.Millis)
		switch {
		case c.Error != "":
			sum.Errors++
			continue
		case c.Reject != "":
			sum.Rejects[c.Reject]++
			continue
		case !c.IsAsk:
			sum.NotAsk++
			continue
		}
		ws.Asks++
		if asked, labelled := r.Label.asked(); labelled && asked {
			ws.LabelledAsk++
		} else if labelled {
			ws.LabelledNotAsk++
		}
		switch {
		case !r.Detector.Matched:
			sum.Raised++
			sum.RaisedShapes[c.After.Shape]++
		case c.After.Shape == ProseShapeOpen:
			sum.Agreed++
		default:
			sum.Upgraded[c.After.Shape]++
		}
	}
	slices.Sort(millis)
	if n := len(millis); n > 0 {
		sum.MedianMillis = millis[n/2]
		sum.P95Millis = millis[min(n-1, n*95/100)]
	}
	return sum
}

// Write prints the summary as text.
func (s CorpusClassifySummary) Write(w io.Writer) error {
	var b strings.Builder
	pct := func(n, d int) string {
		v, ok := ratio(n, d)
		if !ok {
			return "n/a"
		}
		return fmt.Sprintf("%.1f%%", v*100)
	}
	fmt.Fprintf(&b, "classifier: %d of %d turns pass the pre-filter (%s); the model was called for %d\n", s.Gated, s.Rows, pct(s.Gated, s.Rows), s.Called)
	b.WriteString("per reason (sent, called, asks, of them labelled ask, labelled not ask):\n")
	whys := make([]string, 0, len(s.ByWhy))
	for why := range s.ByWhy {
		whys = append(whys, why)
	}
	slices.Sort(whys)
	for _, why := range whys {
		ws := s.ByWhy[why]
		fmt.Fprintf(&b, "  %-18s %5d %5d %5d %5d %5d\n", why, ws.Gated, ws.Called, ws.Asks, ws.LabelledAsk, ws.LabelledNotAsk)
	}
	rejected := 0
	checks := make([]string, 0, len(s.Rejects))
	for check, n := range s.Rejects {
		rejected += n
		checks = append(checks, fmt.Sprintf("%s=%d", check, n))
	}
	slices.Sort(checks)
	fmt.Fprintf(&b, "answers: %d failed calls, %d rejected by validation (%s of calls; %s), %d not an ask\n",
		s.Errors, rejected, pct(rejected, s.Called), cmp.Or(strings.Join(checks, " "), "none"), s.NotAsk)
	shapes := func(m map[ProseShape]int) string {
		var parts []string
		for _, shape := range []ProseShape{ProseShapeConfirm, ProseShapeChoice, ProseShapeMulti, ProseShapeOpen} {
			if m[shape] > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", shape, m[shape]))
			}
		}
		return cmp.Or(strings.Join(parts, " "), "none")
	}
	upgraded := 0
	for _, n := range s.Upgraded {
		upgraded += n
	}
	fmt.Fprintf(&b, "cards: %d raised where the detector had none (%s); %d open asks given a shape (%s); %d left open\n",
		s.Raised, shapes(s.RaisedShapes), upgraded, shapes(s.Upgraded), s.Agreed)
	fmt.Fprintf(&b, "stakes: %d of %d cards elevated (%s)\n", s.Elevated, s.Cards, pct(s.Elevated, s.Cards))
	fmt.Fprintf(&b, "latency of a call: median %d ms, p95 %d ms\n", s.MedianMillis, s.P95Millis)
	_, err := io.WriteString(w, b.String())
	return err
}
