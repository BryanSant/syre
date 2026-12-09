package hublink

import (
	"slices"
	"testing"
)

func TestActiveSet(t *testing.T) {
	var s ActiveSet
	if ids := s.IDs(); len(ids) != 0 {
		t.Fatalf("zero value: %v", ids)
	}
	if !s.Add("b") || !s.Add("a") || s.Add("b") {
		t.Fatal("Add must report a repeated id")
	}
	if got := s.IDs(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("ids = %v", got)
	}
	s.Remove("b")
	s.Remove("missing")
	if got := s.IDs(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("after remove: %v", got)
	}
}
