package spool

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)} }

// vitals records hold "v:<samples>"; merging sums the samples.
func mergeTest(_ time.Time, recs []Record) ([]byte, error) {
	n := 0
	for _, r := range recs {
		k, err := strconv.Atoi(strings.TrimPrefix(string(r.Data), "v:"))
		if err != nil {
			return nil, err
		}
		n += k
	}
	return []byte("v:" + strconv.Itoa(n)), nil
}

func open(t *testing.T, dir string, c *clock, mut func(*Options)) *Spool {
	t.Helper()
	o := Options{Dir: dir, SyncEvery: -1, Now: c.now, MergeVitals: mergeTest,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if mut != nil {
		mut(&o)
	}
	s, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustAppend(t *testing.T, s *Spool, class Class, key, data string) uint64 {
	t.Helper()
	seq, err := s.Append(class, key, []byte(data))
	if err != nil {
		t.Fatalf("append %q: %v", data, err)
	}
	return seq
}

// readAll reads every record from from on.
func readAll(s *Spool, from uint64) []Record {
	var out []Record
	for {
		recs, next := s.Read(from, 7, 1<<20)
		out = append(out, recs...)
		if len(recs) == 0 {
			return out
		}
		from = next
	}
}

func datas(recs []Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Data)
	}
	return out
}

func TestAppendReadAckReopen(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	for i := 1; i <= 10; i++ {
		if seq := mustAppend(t, s, ClassChat, "", fmt.Sprintf("m%d", i)); seq != uint64(i) {
			t.Fatalf("seq %d, want %d", seq, i)
		}
		c.add(time.Second)
	}
	got := readAll(s, 1)
	if len(got) != 10 || got[0].Seq != 1 || got[9].Seq != 10 || string(got[4].Data) != "m5" || got[4].Class != ClassChat {
		t.Fatalf("read %v", datas(got))
	}
	if !got[1].At.Equal(got[0].At.Add(time.Second)) {
		t.Fatalf("timestamps not kept: %v %v", got[0].At, got[1].At)
	}
	s.Ack(5)
	if first, last := s.Bounds(); first != 6 || last != 10 {
		t.Fatalf("bounds %d..%d, want 6..10", first, last)
	}
	epoch := s.Epoch()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = open(t, dir, c, nil)
	defer s.Close()
	if s.Epoch() != epoch {
		t.Fatal("epoch changed across reopen")
	}
	got = readAll(s, 6)
	if len(got) != 5 || got[0].Seq != 6 || string(got[4].Data) != "m10" {
		t.Fatalf("after reopen read %v", datas(got))
	}
	// A seq is never reused after a restart (it may have been sent before a crash).
	if seq := mustAppend(t, s, ClassChat, "", "m11"); seq <= 10 {
		t.Fatalf("seq %d reused after reopen", seq)
	}
	if first, _ := s.Bounds(); first != 6 {
		t.Fatalf("first unacked %d, want 6", first)
	}
}

func TestRotationAndAckDeletesSegments(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.SegmentBytes = 300 })
	defer s.Close()
	for i := 1; i <= 60; i++ {
		mustAppend(t, s, ClassTaskEvent, "", fmt.Sprintf("event-%03d-%s", i, strings.Repeat("x", 20)))
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if len(segs) < 5 {
		t.Fatalf("expected rotation into several segments, got %d", len(segs))
	}
	if got := readAll(s, 1); len(got) != 60 {
		t.Fatalf("read %d across segments, want 60", len(got))
	}
	s.Ack(45)
	after, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if len(after) >= len(segs) {
		t.Fatalf("acked segments not deleted: %d → %d", len(segs), len(after))
	}
	got := readAll(s, 46)
	if len(got) != 15 || got[0].Seq != 46 {
		t.Fatalf("after ack read %d from %d", len(got), got[0].Seq)
	}
	st := s.Status()
	if st.Records != 15 || st.AckedSeq != 45 || st.LastSeq != 60 {
		t.Fatalf("status %+v", st)
	}
}

func TestTornTailIsTruncated(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	for i := 1; i <= 3; i++ {
		mustAppend(t, s, ClassChat, "", fmt.Sprintf("m%d", i))
	}
	s.Close()
	segs, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if len(segs) != 1 {
		t.Fatalf("segments %v", segs)
	}
	// A crash in the middle of the third record: cut it short and add junk.
	raw, _ := os.ReadFile(segs[0])
	raw = append(raw[:len(raw)-4], 0xde, 0xad)
	if err := os.WriteFile(segs[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, c, nil)
	got := readAll(s, 1)
	if len(got) != 2 || string(got[1].Data) != "m2" {
		t.Fatalf("after torn tail read %v", datas(got))
	}
	seq := mustAppend(t, s, ClassChat, "", "m4")
	s.Close()

	// A flipped bit in a record is caught by its CRC: the rest of that segment is
	// dropped, earlier records (and later segments: m4 went to a new one) survive.
	s = open(t, dir, c, nil)
	if got := readAll(s, 1); len(got) != 3 || got[2].Seq != seq {
		t.Fatalf("after recovery+append read %v", datas(got))
	}
	s.Close()
	segs, _ = filepath.Glob(filepath.Join(dir, "*.seg"))
	raw, _ = os.ReadFile(segs[0])
	i := bytes.Index(raw, []byte("m2"))
	raw[i] ^= 0xff
	if err := os.WriteFile(segs[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, c, nil)
	defer s.Close()
	if got := datas(readAll(s, 1)); strings.Join(got, ",") != "m1,m4" {
		t.Fatalf("after CRC failure read %v", got)
	}
}

// A daemon restarts in the middle of a replay: the next connection resumes from what the
// hub applied, not from what was sent.
func TestRestartMidReplay(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	for i := 1; i <= 100; i++ {
		mustAppend(t, s, ClassChat, "", fmt.Sprintf("m%d", i))
	}
	recs, _ := s.Read(1, 40, 1<<20)
	s.MarkSent(recs[len(recs)-1].Seq)
	s.Close()

	s = open(t, dir, c, nil)
	defer s.Close()
	s.Resumed(30) // the hub applied 30 of the 40 sent before the restart
	got := readAll(s, 31)
	if len(got) != 70 || got[0].Seq != 31 || got[69].Seq != 100 {
		t.Fatalf("replay after restart: %d records from %d", len(got), got[0].Seq)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq != got[i-1].Seq+1 {
			t.Fatalf("gap or reorder at %d: %d after %d", i, got[i].Seq, got[i-1].Seq)
		}
	}
	if first, _ := s.Bounds(); first != 31 {
		t.Fatalf("first unacked %d, want 31", first)
	}
}

// Live records written during a replay are sent after it, in seq order, without gaps.
func TestReplayThenLiveOrdering(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.SegmentBytes = 2048 })
	defer s.Close()
	for i := 1; i <= 500; i++ {
		mustAppend(t, s, ClassChat, "", fmt.Sprintf("old%d", i))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 500; i++ {
			if _, err := s.Append(ClassChat, "", []byte(fmt.Sprintf("live%d", i))); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	var got []Record
	from := uint64(1)
	deadline := time.Now().Add(10 * time.Second)
	for len(got) < 1000 && time.Now().Before(deadline) {
		ch := s.Changed()
		recs, next := s.Read(from, 16, 1<<20)
		got = append(got, recs...)
		from = next
		if len(recs) == 0 {
			select {
			case <-ch:
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	<-done
	if len(got) != 1000 {
		t.Fatalf("got %d records, want 1000", len(got))
	}
	for i, r := range got {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d", i, r.Seq)
		}
		want := fmt.Sprintf("old%d", i+1)
		if i >= 500 {
			want = fmt.Sprintf("live%d", i-499)
		}
		if string(r.Data) != want {
			t.Fatalf("record %d is %q, want %q", i, r.Data, want)
		}
	}
}

// Keyed (activity) records superseded by a newer one with the same key are skipped.
func TestCollapseKeyedRecords(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	defer s.Close()
	mustAppend(t, s, ClassActivity, "a", "a1")
	mustAppend(t, s, ClassActivity, "b", "b1")
	mustAppend(t, s, ClassChat, "", "chat")
	mustAppend(t, s, ClassActivity, "a", "a2")
	recs, next := s.Read(1, 100, 1<<20)
	if got := strings.Join(datas(recs), ","); got != "b1,chat,a2" || next != 5 {
		t.Fatalf("read %s next %d", got, next)
	}
	// The newest state is only ever sent once it is the newest.
	recs, next = s.Read(1, 1, 1<<20)
	if len(recs) != 1 || string(recs[0].Data) != "b1" || next != 3 {
		t.Fatalf("first record %v next %d", datas(recs), next)
	}
}

// Over budget, unsent vitals are compacted first (1 min, then 1 h), then superseded
// activity; transcripts and statuses are never dropped, and a spool still over budget
// says it is full and stops keeping vitals and activity only.
func TestCompactionOrder(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.SegmentBytes = 4096; o.MaxBytes = 1 << 30 })
	defer s.Close()
	// Two hours of 15-second vitals, activity ticks and a few transcript events.
	var chats []string
	for i := 0; i < 480; i++ {
		mustAppend(t, s, ClassVitals, "", "v:1")
		if i%10 == 0 {
			mustAppend(t, s, ClassActivity, "activity:chat:c", fmt.Sprintf("act%d", i))
		}
		if i%40 == 0 {
			d := fmt.Sprintf("chat%d", i)
			chats = append(chats, d)
			mustAppend(t, s, ClassChat, "", d)
			mustAppend(t, s, ClassFinalStatus, "", "status"+d)
		}
		c.add(15 * time.Second)
	}
	total := s.Status().Bytes

	count := func() (vitals, samples, activity, chat, status int) {
		for _, g := range s.segs {
			for _, e := range g.entries {
				switch e.class {
				case ClassVitals:
					vitals++
				case ClassActivity:
					activity++
				case ClassChat:
					chat++
				case ClassFinalStatus:
					status++
				case ClassOther, ClassQuestion, ClassTaskEvent, ClassStatus, ClassReport:
				}
			}
		}
		// Read without collapse: raw records.
		for _, g := range s.segs {
			for _, e := range g.entries {
				if e.class == ClassVitals {
					buf := make([]byte, e.size)
					_, _ = g.f.ReadAt(buf, e.off)
					r, _ := decode(buf)
					n, _ := strconv.Atoi(strings.TrimPrefix(string(r.Data), "v:"))
					samples += n
				}
			}
		}
		return
	}

	// Within budget: nothing happens.
	if res := s.Compact(); res.Level != 0 || res.Merged != 0 {
		t.Fatalf("compacted within budget: %+v", res)
	}

	// Slightly over budget: one-minute vitals are enough.
	s.opts.MaxBytes = total - 1000
	res := s.Compact()
	v, n, a, ch, st := count()
	if res.Level != levelVitalsMinute || res.Full != "" || a != 48 || ch != len(chats) || st != len(chats) || n != 480 {
		t.Fatalf("level-1 compaction: %+v vitals=%d samples=%d activity=%d chat=%d status=%d", res, v, n, a, ch, st)
	}
	if v >= 480 || v < 100 {
		t.Fatalf("vitals not merged to minutes: %d records", v)
	}

	// Room for little more than the transcript and statuses: hourly vitals, then the
	// superseded activity goes.
	var keep int64
	for _, g := range s.segs {
		for _, e := range g.entries {
			if e.class == ClassChat || e.class == ClassFinalStatus {
				keep += e.size
			}
		}
	}
	s.opts.MaxBytes = keep + 2000
	res = s.Compact()
	v, n, a, ch, st = count()
	if n != 480 || ch != len(chats) || st != len(chats) {
		t.Fatalf("compaction lost samples or transcript: %+v samples=%d chat=%d status=%d", res, n, ch, st)
	}
	// Merging stays within a segment: at most one record per hour per segment.
	if v > 2*len(s.segs) {
		t.Fatalf("vitals not merged to hours: %d records in %d segments", v, len(s.segs))
	}
	// Activity is only dropped (oldest segments first) once vitals could not make room,
	// and only as much as needed.
	if res.Level < levelActivity || a >= 48 || res.Full != "" {
		t.Fatalf("superseded activity not dropped: level %d, %d left", res.Level, a)
	}
	// The newest activity state survives.
	var last string
	for _, r := range readAll(s, 1) {
		if r.Class == ClassActivity {
			last = string(r.Data)
		}
	}
	if last != "act470" {
		t.Fatalf("latest activity %q, want act470", last)
	}

	// Impossible budget: full. Transcripts and statuses are still kept; vitals are not.
	s.opts.MaxBytes = 100
	res = s.Compact()
	if res.Full == "" || s.Status().Full == "" {
		t.Fatalf("spool not full: %+v", res)
	}
	_, _, _, ch, st = count()
	if ch != len(chats) || st != len(chats) {
		t.Fatalf("full spool dropped transcript or statuses: chat=%d status=%d", ch, st)
	}
	if _, err := s.Append(ClassVitals, "", []byte("v:1")); !errors.Is(err, ErrFull) {
		t.Fatalf("vitals appended to a full spool: %v", err)
	}
	mustAppend(t, s, ClassChat, "", "still kept")
	if s.Status().Dropped == 0 {
		t.Fatal("dropped vitals not counted")
	}
	// Acknowledging frees room: the spool is no longer full.
	s.opts.MaxBytes = 1 << 30
	s.Ack(s.Status().LastSeq)
	if s.Status().Full != "" {
		t.Fatal("spool still full after everything was acknowledged")
	}
	mustAppend(t, s, ClassVitals, "", "v:1")
}

// Compaction never touches a record already handed to a hub: it may have been applied.
func TestCompactionSkipsSentRecords(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.SegmentBytes = 1 << 20 })
	defer s.Close()
	for i := 0; i < 40; i++ {
		mustAppend(t, s, ClassVitals, "", "v:1")
		c.add(15 * time.Second)
	}
	s.Resumed(0)
	s.MarkSent(40)
	s.opts.MaxBytes = 10
	s.Compact()
	if got := readAll(s, 1); len(got) != 40 {
		t.Fatalf("sent records were compacted: %d left", len(got))
	}
	// Once the hub says it applied only 20, the 20 newer ones may be compacted.
	s.Resumed(20)
	s.Compact()
	got := readAll(s, 21)
	if len(got) >= 20 || len(got) == 0 {
		t.Fatalf("unsent vitals not compacted: %d", len(got))
	}
	n := 0
	for _, r := range got {
		k, _ := strconv.Atoi(strings.TrimPrefix(string(r.Data), "v:"))
		n += k
	}
	if n != 20 || got[0].Seq < 21 {
		t.Fatalf("compacted records %v", datas(got))
	}
}

// Expired vitals go at the last level; an old transcript keeps the spool full.
func TestCompactionAgeBudget(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.MaxAge = time.Hour; o.SegmentBytes = 512 })
	defer s.Close()
	for i := 0; i < 20; i++ {
		mustAppend(t, s, ClassVitals, "", "v:1")
		c.add(time.Minute)
	}
	c.add(2 * time.Hour)
	mustAppend(t, s, ClassChat, "", "recent")
	res := s.Compact()
	if res.Full != "" {
		t.Fatalf("expired vitals not dropped: %+v", res)
	}
	if got := datas(readAll(s, 1)); len(got) != 1 || got[0] != "recent" {
		t.Fatalf("left %v", got)
	}
	mustAppend(t, s, ClassVitals, "", "v:1")
	s2dir := t.TempDir()
	s2 := open(t, s2dir, c, func(o *Options) { o.MaxAge = time.Hour })
	defer s2.Close()
	mustAppend(t, s2, ClassChat, "", "old transcript")
	c.add(2 * time.Hour)
	if res := s2.Compact(); res.Full == "" {
		t.Fatal("an old transcript must keep the spool full (never dropped)")
	}
	if got := readAll(s2, 1); len(got) != 1 {
		t.Fatal("old transcript dropped")
	}
}

func TestBackgroundSync(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, SyncEvery: 10 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, ClassChat, "", "x")
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		dirty := s.dirty
		s.mu.Unlock()
		if !dirty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background sync never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ClassChat, "", []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("append after close: %v", err)
	}
}

func TestBindHubMatchAndReopen(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	if s.HubID() != "" {
		t.Fatalf("fresh spool hub id %q, want empty", s.HubID())
	}
	epoch := s.Epoch()
	res, err := s.BindHub("hub-A")
	if err != nil || res.Reset || s.HubID() != "hub-A" || s.Epoch() != epoch {
		t.Fatalf("first bind: res=%+v err=%v hub=%q epoch=%q", res, err, s.HubID(), s.Epoch())
	}
	// Records written while disconnected stay tagged with hub-A across restarts.
	mustAppend(t, s, ClassChat, "", "m1")
	mustAppend(t, s, ClassChat, "", "m2")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := open(t, dir, c, nil)
	defer s2.Close()
	if s2.HubID() != "hub-A" || s2.Epoch() != epoch {
		t.Fatalf("after reopen: hub=%q epoch=%q", s2.HubID(), s2.Epoch())
	}
	res, err = s2.BindHub("hub-A")
	if err != nil || res.Reset || s2.Epoch() != epoch {
		t.Fatalf("matching bind: res=%+v err=%v epoch=%q", res, err, s2.Epoch())
	}
	if got := datas(readAll(s2, 1)); len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("replayed records %v, want [m1 m2]", got)
	}
}

func TestBindHubMismatchDeletesOldSpoolAndStartsFreshEpoch(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	if _, err := s.BindHub("hub-A"); err != nil {
		t.Fatal(err)
	}
	oldEpoch := s.Epoch()
	mustAppend(t, s, ClassChat, "", "from-A-1")
	mustAppend(t, s, ClassChat, "", "from-A-2")

	c.add(time.Minute)
	res, err := s.BindHub("hub-B")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reset || res.OldHubID != "hub-A" || res.NewEpoch == "" || res.NewEpoch == oldEpoch {
		t.Fatalf("mismatch bind result: %+v (oldEpoch=%q)", res, oldEpoch)
	}
	if s.HubID() != "hub-B" || s.Epoch() != res.NewEpoch {
		t.Fatalf("post-mismatch spool: hub=%q epoch=%q", s.HubID(), s.Epoch())
	}
	if got := readAll(s, 1); len(got) != 0 {
		t.Fatalf("active spool must be empty after a hub change, got %v", datas(got))
	}
	if seq := mustAppend(t, s, ClassChat, "", "from-B-1"); seq != 1 {
		t.Fatalf("first seq in new epoch = %d, want 1", seq)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// The old spool is gone: nothing but the active spool is left next to it.
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "w1" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("entries next to the spool = %v, want [w1]", names)
	}

	// Reopening the active spool keeps hub-B and only its new record.
	s2 := open(t, dir, c, nil)
	defer s2.Close()
	if s2.HubID() != "hub-B" || s2.Epoch() != res.NewEpoch {
		t.Fatalf("reopened active spool: hub=%q epoch=%q", s2.HubID(), s2.Epoch())
	}
	if got := datas(readAll(s2, 1)); len(got) != 1 || got[0] != "from-B-1" {
		t.Fatalf("reopened active records %v, want [from-B-1]", got)
	}
}

func TestBindHubNeverBoundAdoptsFirstHubAndKeepsRecords(t *testing.T) {
	// A fresh daemon spools its first records (facts, vitals) before it learns the hub's
	// id; they belong to the first hub it binds to and must be replayed, not deleted.
	parent := t.TempDir()
	dir := filepath.Join(parent, "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	defer s.Close()
	mustAppend(t, s, ClassVitals, "", "first-vitals")

	res, err := s.BindHub("hub-A")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reset {
		t.Fatalf("a never-bound spool was reset: %+v", res)
	}
	if s.HubID() != "hub-A" || len(readAll(s, 1)) != 1 {
		t.Fatalf("post-bind state: hub=%q recs=%d", s.HubID(), len(readAll(s, 1)))
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Fatalf("a never-bound spool must stay in place, found %d entries", len(entries))
	}
}

// Bounds and Status.LastSeq report the highest seq actually written (or acked across
// restarts), not the ahead-of-use seq reservation, and reset cleanly after BindHub starts a fresh epoch.
func TestBoundsAndStatusUseLastWrittenSeqNotReservation(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	if _, err := s.BindHub("hub-A"); err != nil {
		t.Fatal(err)
	}
	if first, last := s.Bounds(); first != 1 || last != 0 {
		t.Fatalf("empty spool bounds = %d..%d, want 1..0", first, last)
	}
	mustAppend(t, s, ClassChat, "", "m1")
	mustAppend(t, s, ClassChat, "", "m2")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening advances s.next past the 4096-seq reservation, but Bounds/Status.LastSeq
	// must still report 2 (the last written seq), not 4097.
	s = open(t, dir, c, nil)
	if first, last := s.Bounds(); first != 1 || last != 2 {
		t.Fatalf("reopened bounds = %d..%d, want 1..2", first, last)
	}
	if st := s.Status(); st.LastSeq != 2 {
		t.Fatalf("reopened Status.LastSeq = %d, want 2", st.LastSeq)
	}

	// Acking all records and reopening must still report last == acked (2), not the reservation.
	s.Ack(2)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, c, nil)
	if _, last := s.Bounds(); last != 2 {
		t.Fatalf("reopened fully-acked bounds last = %d, want 2", last)
	}
	if st := s.Status(); st.LastSeq != 2 || st.AckedSeq != 2 {
		t.Fatalf("reopened fully-acked status = %+v, want LastSeq=2 AckedSeq=2", st)
	}

	// Appending after reopen uses a reserved seq (> 4096) and updates last to that written seq.
	seq := mustAppend(t, s, ClassChat, "", "m3")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, c, nil)
	defer s.Close()
	if first, last := s.Bounds(); first != seq || last != seq {
		t.Fatalf("after second reopen bounds = %d..%d, want %d..%d", first, last, seq, seq)
	}

	// A hub change via BindHub resets Bounds and Status.LastSeq to an empty new epoch.
	c.add(time.Minute)
	res, err := s.BindHub("hub-B")
	if err != nil || !res.Reset {
		t.Fatalf("BindHub mismatch: res=%+v err=%v", res, err)
	}
	if first, last := s.Bounds(); first != 1 || last != 0 {
		t.Fatalf("post-reset bounds = %d..%d, want 1..0", first, last)
	}
	if st := s.Status(); st.LastSeq != 0 || st.AckedSeq != 0 {
		t.Fatalf("post-reset status = %+v, want LastSeq=0 AckedSeq=0", st)
	}
}

// TestBindHubSurvivesABrieflyHeldStateFile: another process holding spool.json open (on
// Windows that refuses the replace) only delays the bind; it is durable afterwards.
func TestBindHubSurvivesABrieflyHeldStateFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	f, err := os.Open(filepath.Join(dir, "spool.json"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		f.Close()
	}()
	if _, err := s.BindHub("hub-A"); err != nil {
		t.Fatalf("bind while the state file is held: %v", err)
	}
	if err := s.Status().Err; err != nil {
		t.Fatalf("status error after a successful bind: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := open(t, dir, c, nil)
	defer s2.Close()
	if s2.HubID() != "hub-A" {
		t.Fatalf("hub id after reopen %q, want hub-A", s2.HubID())
	}
}

// TestBindHubHeldStateFileFailsCleanly: a hold that outlasts the retry fails the bind
// with a visible error, keeps the previous state (unbound) in memory and on disk, and a
// later bind succeeds.
func TestBindHubHeldStateFileFailsCleanly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("an open file never blocks a rename outside Windows")
	}
	dir := filepath.Join(t.TempDir(), "w1")
	c := newClock()
	s := open(t, dir, c, nil)
	defer s.Close()
	epoch := s.Epoch()
	f, err := os.Open(filepath.Join(dir, "spool.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.BindHub("hub-A")
	f.Close()
	if err == nil {
		t.Fatal("bind succeeded while the state file was held throughout")
	}
	if s.HubID() != "" || s.Status().Err == nil {
		t.Fatalf("after a failed bind: hub=%q status err=%v, want unbound with an error", s.HubID(), s.Status().Err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "spool.json"))
	if !strings.Contains(string(raw), epoch) || strings.Contains(string(raw), "hub-A") {
		t.Fatalf("state file after a failed bind: %s", raw)
	}
	if _, err := s.BindHub("hub-A"); err != nil || s.HubID() != "hub-A" {
		t.Fatalf("bind after release: hub=%q err=%v", s.HubID(), err)
	}
}

// A failed fsync of a sync-now record is the spool's error and leaves the segment dirty
// until a sync succeeds: the record is never reported durable when it may not be.
func TestFailedSyncIsNotReportedDurable(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	defer s.Close()
	fail := errors.New("disk on fire")
	s.fsync = func(*os.File) error { return fail }
	mustAppend(t, s, ClassFinalStatus, "", "done")
	if err := s.Status().Err; !errors.Is(err, fail) {
		t.Fatalf("status error after a failed fsync = %v, want %v", err, fail)
	}
	// A later append that needs no sync does not hide it.
	mustAppend(t, s, ClassChat, "", "x")
	if err := s.Status().Err; !errors.Is(err, fail) {
		t.Fatalf("status error after a later append = %v, want %v", err, fail)
	}
	s.mu.Lock()
	dirty := s.dirty
	s.mu.Unlock()
	if !dirty {
		t.Fatal("segment marked synced after a failed fsync")
	}
	s.fsync = (*os.File).Sync
	s.Sync()
	if err := s.Status().Err; err != nil {
		t.Fatalf("status error after a successful sync = %v", err)
	}
}

// Compaction while over budget rewrites the active segment in place: repeated runs do
// not leave a new segment file (and fd) each.
func TestCompactionDoesNotSealTheActiveSegment(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.MaxBytes = 300 })
	defer s.Close()
	for i := 0; i < 50; i++ {
		mustAppend(t, s, ClassActivity, "activity:chat:c", fmt.Sprintf("act%d", i))
		if res := s.Compact(); res.Full != "" {
			t.Fatalf("spool full at %d: %+v", i, res)
		}
		c.add(time.Second)
	}
	if n := len(s.segs); n != 1 {
		t.Fatalf("%d segments after repeated compaction, want 1", n)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if len(files) != 1 {
		t.Fatalf("%d segment files, want 1", len(files))
	}
	// Superseded activity in the active segment was still compacted.
	var acts int
	for _, e := range s.segs[0].entries {
		if e.class == ClassActivity {
			acts++
		}
	}
	if acts > 5 {
		t.Fatalf("%d activity records left in the active segment: superseded ones not dropped", acts)
	}
}

// Appends while over budget inside the compaction window arm one timer, not a goroutine
// each.
func TestOverBudgetAppendsDoNotSpawnGoroutines(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, MaxBytes: 10, SyncEvery: time.Hour,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustAppend(t, s, ClassChat, "", "first")
	time.Sleep(50 * time.Millisecond) // the first compaction runs
	before := runtime.NumGoroutine()
	for i := 0; i < 200; i++ {
		mustAppend(t, s, ClassChat, "", "x")
		time.Sleep(100 * time.Microsecond)
	}
	if after := runtime.NumGoroutine(); after > before+5 {
		t.Fatalf("goroutines grew from %d to %d while over budget", before, after)
	}
}

// A compaction temp file left by a crash is removed when the spool opens.
func TestOpenRemovesCompactionLeftovers(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	mustAppend(t, s, ClassChat, "", "x")
	s.Close()
	tmp := filepath.Join(dir, segName(1)+".tmp")
	if err := os.WriteFile(tmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	s = open(t, dir, c, nil)
	defer s.Close()
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("compaction leftover still there: %v", err)
	}
	if got := datas(readAll(s, 1)); len(got) != 1 || got[0] != "x" {
		t.Fatalf("records after reopen: %v", got)
	}
}

// A segment whose file could not be reopened after a rewrite is reopened when next
// read, and the spool keeps appending.
func TestSegmentReopenedAfterARewriteLostItsFile(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, nil)
	defer s.Close()
	mustAppend(t, s, ClassChat, "", "a")
	s.mu.Lock()
	s.segs[0].closeFile()
	s.mu.Unlock()
	mustAppend(t, s, ClassChat, "", "b")
	if got := datas(readAll(s, 1)); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("records = %v, want [a b]", got)
	}
}

// Compaction drops only superseded compactable records; a keyed record of another class
// is never dropped.
func TestCompactionKeepsKeyedNonActivity(t *testing.T) {
	dir, c := t.TempDir(), newClock()
	s := open(t, dir, c, func(o *Options) { o.MaxBytes = 10 })
	defer s.Close()
	mustAppend(t, s, ClassReport, "k", "r1")
	mustAppend(t, s, ClassReport, "k", "r2")
	s.Compact()
	n := 0
	for _, g := range s.segs {
		n += len(g.entries)
	}
	if n != 2 {
		t.Fatalf("%d records left, want both keyed reports", n)
	}
}
