package controller

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Vitals and load history (SYR-WY5F2). Every heartbeat's vitals and smoothed load are
// folded into the machine's current 15-second bucket in memory; finished buckets are
// written to the raw tier once a minute (and at shutdown). Once an hour the store rolls
// complete hours up into hourly rows and complete days into daily rows and prunes each
// tier past its retention (12 h raw, 30 days hourly, 365 days daily). GET /api/fleet/load
// reads the finest tier that covers its range: raw for 12h, hourly for 24h, 3d and 1w.

const (
	// vitalsFlushEvery is how often finished buckets are written.
	vitalsFlushEvery = time.Minute

	loadDefaultRange  = "12h"
	loadDefaultPoints = 48
	loadMinPoints     = 12
	loadMaxPoints     = 336
)

// VitalsRetentionText says how long machine history is kept, in plain words (shown with
// the load strips).
const VitalsRetentionText = "Machine history keeps every sample for 12 hours, hourly summaries for 30 days and daily summaries for a year."

// loadRange is a GET /api/fleet/load range and the tier it reads.
type loadRange struct {
	span   time.Duration
	hourly bool // read hourly roll-ups (points are whole hours); else the raw tier
}

// loadRanges are the ranges GET /api/fleet/load accepts.
var loadRanges = map[string]loadRange{
	"12h": {span: 12 * time.Hour},
	"24h": {span: 24 * time.Hour, hourly: true},
	"3d":  {span: 3 * 24 * time.Hour, hourly: true},
	"1w":  {span: 7 * 24 * time.Hour, hourly: true},
}

// vitalsBucket accumulates one machine's heartbeats over the current VitalsBucket.
type vitalsBucket struct {
	start                         time.Time // bucket start, UTC
	n                             int
	cpu, loadAvg, mem, swap, load float64 // sums
	memTotal                      uint64
	gpu                           float64 // sum over gpuN heartbeats
	gpuN                          int
	loadMax                       float64
	cause                         capacity.LoadCause // cause at loadMax
	// spoolSeq is the highest daemon spool seq folded in: storing the bucket advances the
	// machine's applied seq with it (hub_spool.go).
	spoolSeq uint64
}

// add folds one heartbeat at now into the bucket. When now falls in a later bucket the
// accumulated one is returned as finished (n > 0) and a new one starts.
func (b vitalsBucket) add(now time.Time, m *protocol.WorkerMetrics, score float64, cause capacity.LoadCause) (cur, finished vitalsBucket) {
	start := now.UTC().Truncate(store.VitalsBucket)
	if b.n > 0 && !b.start.Equal(start) {
		finished, b = b, vitalsBucket{}
	}
	if b.n == 0 {
		b.start = start
	}
	if m != nil {
		b.cpu += m.CPUPercent
		b.loadAvg += m.LoadAvg
		b.mem += float64(m.MemUsedMB)
		b.swap += float64(m.SwapUsedMB)
		if m.MemTotalMB > 0 {
			b.memTotal = m.MemTotalMB
		}
		if m.GPUPercent != nil {
			b.gpu += *m.GPUPercent
			b.gpuN++
		}
	}
	b.load += score
	b.n++
	if b.n == 1 || score > b.loadMax {
		b.loadMax, b.cause = score, cause
	}
	return b, finished
}

// sample is the bucket as a raw-tier row (means).
func (b vitalsBucket) sample(workerID string) store.VitalsSample {
	n := float64(b.n)
	s := store.VitalsSample{
		WorkerID: workerID, At: b.start, N: b.n,
		CPU: b.cpu / n, LoadAvg: b.loadAvg / n, Mem: b.mem / n, MemTotal: b.memTotal, Swap: b.swap / n,
		Load: b.load / n, LoadMax: b.loadMax, Cause: string(b.cause), SpoolSeq: b.spoolSeq,
	}
	if b.gpuN > 0 {
		g := b.gpu / float64(b.gpuN)
		s.GPU, s.GPUN = &g, b.gpuN
	}
	return s
}

// vitalsLoop writes finished buckets every vitalsFlushEvery and rolls up once an hour
// (and once at start, catching up after a restart or a long gap) until the hub stops.
func (h *Hub) vitalsLoop(ctx context.Context) {
	if h.store == nil {
		return
	}
	h.rollupVitals(ctx, time.Now())
	h.rollupMetrics(ctx, time.Now())
	t := time.NewTicker(vitalsFlushEvery)
	defer t.Stop()
	lastHour := time.Now().Truncate(time.Hour)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			h.flushVitals(ctx, false)
			h.flushMetrics(ctx, false)
			h.flushBlocks(ctx)
			h.observed.PurgeTranscripts(ctx, now)
			if hr := now.Truncate(time.Hour); hr.After(lastHour) {
				lastHour = hr
				h.rollupVitals(ctx, now)
				h.rollupMetrics(ctx, now)
			}
		}
	}
}

// rollupVitals runs the store's roll-up and retention.
func (h *Hub) rollupVitals(ctx context.Context, now time.Time) {
	res, err := h.store.RollupVitals(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			h.logger.Warn("machine history roll-up failed", "err", err)
		}
		return
	}
	h.logger.Debug("machine history rolled up", "hourly", res.Hourly, "daily", res.Daily, "pruned", res.Pruned)
}

// flushVitals writes the finished buckets, and with current also every machine's
// in-progress bucket (at shutdown, so a restart keeps it: the restarted hub's partial
// bucket merges into the same row).
func (h *Hub) flushVitals(ctx context.Context, current bool) {
	if h.store == nil {
		return
	}
	h.load.mu.Lock()
	pending := h.load.pending
	h.load.pending = nil
	if current {
		for id, e := range h.load.workers {
			if e.bucket.n > 0 {
				pending = append(pending, e.bucket.sample(id))
				e.bucket = vitalsBucket{}
				h.load.workers[id] = e
			}
		}
	}
	h.load.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	// Not bound to the hub lifetime: Shutdown flushes after canceling it.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := h.store.UpsertVitals(wctx, pending); err != nil {
		h.logger.Warn("machine history not stored", "samples", len(pending), "err", err)
	}
}

// liveVitals returns the buckets not yet written: finished ones waiting for the next
// flush and every machine's in-progress bucket.
func (h *Hub) liveVitals() []store.VitalsSample {
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	out := append([]store.VitalsSample(nil), h.load.pending...)
	for id, e := range h.load.workers {
		if e.bucket.n > 0 {
			out = append(out, e.bucket.sample(id))
		}
	}
	return out
}

// LoadPoint is one aggregated point of a load strip: the sample-weighted mean load, the
// highest load and the cause at that maximum.
type LoadPoint struct {
	Score float64            `json:"score"`
	Max   float64            `json:"max"`
	Cause capacity.LoadCause `json:"cause"`
}

// WorkerLoadHistory is one worker's load strip; a nil point has no data (offline, or
// before history began).
type WorkerLoadHistory struct {
	WorkerID string       `json:"worker_id"`
	Samples  []*LoadPoint `json:"samples"`
}

// LoadHistory is the GET /api/fleet/load response.
type LoadHistory struct {
	Range       string    `json:"range"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	StepSeconds int64     `json:"step_seconds"`
	// Tier is the history tier the points come from: raw or hourly.
	Tier      string              `json:"tier"`
	Retention string              `json:"retention"`
	Workers   []WorkerLoadHistory `json:"workers"`
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// loadCell is one stored (or live) bucket's load: n samples summing to sum, peak max.
type loadCell struct {
	at    time.Time
	n     int
	sum   float64
	max   float64
	cause capacity.LoadCause
}

func cellOf(s store.VitalsSample) loadCell {
	n := max(s.N, 1)
	return loadCell{at: s.At, n: n, sum: s.Load * float64(n), max: s.LoadMax, cause: capacity.LoadCause(s.Cause)}
}

func (a *loadCell) merge(b loadCell) {
	if a.n == 0 || b.max > a.max {
		a.max, a.cause = b.max, b.cause
	}
	a.sum += b.sum
	a.n += b.n
}

// bucketLoad aggregates one worker's cells into points buckets of step starting at start
// (bucket i covers [start+i*step, start+(i+1)*step)), oldest first. Cells outside the
// window are ignored; empty buckets are nil.
func bucketLoad(cells []loadCell, start time.Time, step time.Duration, points int) []*LoadPoint {
	accs := make([]loadCell, points)
	for _, c := range cells {
		d := c.at.Sub(start)
		if d < 0 || step <= 0 {
			continue
		}
		i := int(d / step)
		if i >= points {
			continue
		}
		accs[i].merge(c)
	}
	out := make([]*LoadPoint, points)
	for i, a := range accs {
		if a.n > 0 {
			out[i] = &LoadPoint{Score: round3(a.sum / float64(a.n)), Max: round3(a.max), Cause: a.cause}
		}
	}
	return out
}

// loadWindow returns the step, the point count and the [start, end) window for a range
// split into at most points: the step is whole seconds rounded up to a multiple of align
// (15 s for the raw tier, an hour for hourly roll-ups; points shrink to fit), end is
// the end of the step-aligned bucket holding the current align period (so it is in the
// last point and points stay put between polls), and start = end - points*step.
func loadWindow(span time.Duration, points int, align time.Duration, now time.Time) (step time.Duration, n int, start, end time.Time) {
	alignSec := int64(align / time.Second)
	stepSec := int64(math.Ceil(span.Seconds() / float64(points)))
	stepSec = max((stepSec+alignSec-1)/alignSec*alignSec, alignSec)
	n = int((int64(span/time.Second) + stepSec - 1) / stepSec)
	cur := now.UTC().Unix()/alignSec*alignSec + alignSec
	endSec := (cur + stepSec - 1) / stepSec * stepSec
	step = time.Duration(stepSec) * time.Second
	end = time.Unix(endSec, 0).UTC()
	start = end.Add(-time.Duration(n) * step)
	return step, n, start, end
}

// LoadHistory returns every known worker's load strip over rangeName (a loadRanges key) in
// at most points buckets ending now, including buckets not yet written.
func (h *Hub) LoadHistory(ctx context.Context, rangeName string, points int, now time.Time) (LoadHistory, error) {
	rng, ok := loadRanges[rangeName]
	if !ok {
		return LoadHistory{}, fmt.Errorf("unknown range %q", rangeName)
	}
	align, tier := store.VitalsBucket, "raw"
	if rng.hourly {
		align, tier = time.Hour, "hourly"
	}
	step, n, start, end := loadWindow(rng.span, points, align, now)
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return LoadHistory{}, err
	}
	// The raw tier covers the last 12-13 hours; older hours come from roll-ups.
	rawSince := start
	if rng.hourly {
		if since := now.UTC().Truncate(time.Hour).Add(-store.VitalsRawKeep - time.Hour); since.After(start) {
			rawSince = since
		}
	}
	raw, err := h.store.ListVitals(ctx, rawSince, end)
	if err != nil {
		return LoadHistory{}, err
	}
	for _, s := range h.liveVitals() {
		if !s.At.Before(rawSince) && s.At.Before(end) {
			raw = append(raw, s)
		}
	}
	cells := map[string][]loadCell{}
	if !rng.hourly {
		for _, s := range raw {
			cells[s.WorkerID] = append(cells[s.WorkerID], cellOf(s))
		}
	} else {
		// Hours with raw samples are summed from them (that includes the hours not yet
		// rolled up); the rest come from the hourly roll-ups.
		type key struct {
			worker string
			hour   int64
		}
		hours := map[key]*loadCell{}
		for _, s := range raw {
			k := key{s.WorkerID, s.At.Truncate(time.Hour).Unix()}
			c := hours[k]
			if c == nil {
				c = &loadCell{at: s.At.Truncate(time.Hour)}
				hours[k] = c
			}
			c.merge(cellOf(s))
		}
		rolled, err := h.store.ListVitalsRollups(ctx, store.VitalsHourly, start, end)
		if err != nil {
			return LoadHistory{}, err
		}
		for _, r := range rolled {
			if _, ok := hours[key{r.WorkerID, r.At.Unix()}]; ok {
				continue
			}
			n := max(r.N, 1)
			cells[r.WorkerID] = append(cells[r.WorkerID], loadCell{at: r.At, n: n, sum: r.Load.Avg * float64(n), max: r.Load.Max, cause: capacity.LoadCause(r.Cause)})
		}
		for k, c := range hours {
			cells[k.worker] = append(cells[k.worker], *c)
		}
	}
	res := LoadHistory{
		Range: rangeName, Start: start, End: end, StepSeconds: int64(step / time.Second),
		Tier: tier, Retention: VitalsRetentionText,
		Workers: make([]WorkerLoadHistory, 0, len(workers)),
	}
	for _, w := range workers {
		res.Workers = append(res.Workers, WorkerLoadHistory{
			WorkerID: w.ID, Samples: bucketLoad(cells[w.ID], start, step, n),
		})
	}
	return res, nil
}

// handleFleetLoad serves GET /api/fleet/load?range=12h|24h|3d|1w&points=N.
func (s *Server) handleFleetLoad(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rangeName := q.Get("range")
	if rangeName == "" {
		rangeName = loadDefaultRange
	}
	if _, ok := loadRanges[rangeName]; !ok {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "range must be 12h, 24h, 3d or 1w"})
		return
	}
	points := loadDefaultPoints
	if v := q.Get("points"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "points must be an integer"})
			return
		}
		points = min(max(n, loadMinPoints), loadMaxPoints)
	}
	res, err := s.hub.LoadHistory(r.Context(), rangeName, points, time.Now())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}
