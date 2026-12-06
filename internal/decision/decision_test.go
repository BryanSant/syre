package decision

import (
	"testing"
	"time"
)

func TestSummarize(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := Summarize(since, []Sample{
		{Waited: 4 * time.Minute, Approved: true, FirstLook: true},
		{Waited: 10 * time.Minute, Approved: false, FirstLook: true},
		{Waited: 2 * time.Minute, Approved: true, FirstLook: false},
		{Waited: 30 * time.Second, Approved: true, FirstLook: true},
	})
	want := Summary{Since: since, Decisions: 4, Approved: 3, Rejected: 1, FirstLooks: 3, ApprovedFirstLook: 2, MedianSeconds: 180}
	if s != want {
		t.Fatalf("summary %+v, want %+v", s, want)
	}
	if z := Summarize(since, nil); z.Decisions != 0 || z.MedianSeconds != 0 {
		t.Fatalf("empty summary %+v", z)
	}
}

func TestMedianAndWindow(t *testing.T) {
	t.Parallel()
	if m := Median([]time.Duration{5, 1, 3}); m != 3 {
		t.Fatalf("odd median %v", m)
	}
	if m := Median([]time.Duration{4, 1, 3, 2}); m != 2 {
		t.Fatalf("even median %v", m) // (2+3)/2 in integer nanoseconds
	}
	if Window(0) != DefaultWindow || Window(400) != DefaultWindow || Window(7) != 7*24*time.Hour {
		t.Fatal("window")
	}
}
