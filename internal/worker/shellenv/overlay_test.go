package shellenv

import (
	"slices"
	"testing"
)

func TestOverlayReplacesAndRemoves(t *testing.T) {
	base := []string{"PATH=/bin", "XAI_API_KEY=inherited", "HOME=/h", "Keep=1"}
	got := overlay(base, []string{"XAI_API_KEY=", "GROK_HOME=/slot", "HOME=/a", "HOME=/b", "ABSENT=", "junk"}, false)
	want := []string{"PATH=/bin", "Keep=1", "GROK_HOME=/slot", "HOME=/b"}
	if !slices.Equal(got, want) {
		t.Fatalf("overlay = %v, want %v", got, want)
	}
	if base[1] != "XAI_API_KEY=inherited" || len(base) != 4 {
		t.Fatalf("base changed: %v", base)
	}
	// Windows: keys compare without case.
	got = overlay([]string{"Path=C:\\x", "xai_api_key=k"}, []string{"XAI_API_KEY=", "PATH=C:\\y"}, true)
	if want := []string{"PATH=C:\\y"}; !slices.Equal(got, want) {
		t.Fatalf("folded overlay = %v, want %v", got, want)
	}
	if got := overlay([]string{"xai_api_key=k"}, []string{"XAI_API_KEY="}, false); len(got) != 1 {
		t.Fatalf("case-sensitive overlay removed another key: %v", got)
	}
}
