package subscription

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestXAICentsText(t *testing.T) {
	t.Parallel()
	for in, want := range map[int64]string{0: "0.00", 5: "0.05", 1234: "12.34", 100000: "1000.00", -250: "-2.50"} {
		if got := xaiCentsText(in); got != want {
			t.Errorf("xaiCentsText(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestXAIPrepaidCentsParsesNumberAndTimesOut(t *testing.T) {
	t.Parallel()
	xai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total":{"val":75}}`)) // spent 75 cents past the credit
	}))
	defer xai.Close()
	got, err := xaiPrepaidCents(context.Background(), xai.Client(), xai.URL, xaiCreds{TeamID: "t", Key: "k"})
	if err != nil || got != -75 {
		t.Fatalf("got %d, %v", got, err)
	}
	if _, err := xaiPrepaidCents(context.Background(), xai.Client(), "http://127.0.0.1:1", xaiCreds{TeamID: "t", Key: "SECRETK"}); err == nil || strings.Contains(err.Error(), "SECRETK") {
		t.Fatalf("unreachable error = %v", err)
	}
}
