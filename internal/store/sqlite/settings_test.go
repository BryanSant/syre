package sqlite

import (
	"context"
	"testing"
)

func TestGetSettingReadsOneKey(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, ok, err := s.GetSetting(ctx, "a"); err != nil || ok {
		t.Fatalf("missing key: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	if err := s.SetSettings(ctx, map[string]string{"a": "1", "b": ""}); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := s.GetSetting(ctx, "a"); err != nil || !ok || v != "1" {
		t.Fatalf("a = %q ok=%v err=%v, want 1", v, ok, err)
	}
	if v, ok, err := s.GetSetting(ctx, "b"); err != nil || !ok || v != "" {
		t.Fatalf("b = %q ok=%v err=%v, want stored empty value", v, ok, err)
	}
}
