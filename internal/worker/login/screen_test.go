package login

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"
)

func TestScreenExtractsLongURLIntactPast80Columns(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "screen_long_url_device.ansi"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	sc := NewScreen(DefaultCols, DefaultRows)
	defer sc.Close()
	if _, err := sc.Write(raw); err != nil {
		t.Fatalf("Write: %v", err)
	}

	wantURL := "https://auth.example.test/oauth/authorize?response_type=code&client_id=syre-test-client-id-0123456789&redirect_uri=https%3A%2F%2Fauth.example.test%2Fcallback&scope=openid+profile+offline_access&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=secret-state-token-9876543210"
	if len(wantURL) <= 80 {
		t.Fatalf("test URL must be longer than 80 columns, got %d", len(wantURL))
	}

	got := sc.ExtractURL(regexp.MustCompile(`https://auth\.example\.test/oauth/authorize\?[^\s]+`), "")
	if got != wantURL {
		t.Fatalf("URL mismatch:\n got: %q\nwant: %q\nscreen:\n%s", got, wantURL, sc.Text())
	}

	gotCode := sc.ExtractUserCode(regexp.MustCompile(`Enter code:\s+([A-Z0-9]{4}-[A-Z0-9]{4})`))
	if gotCode != "WXYZ-9876" {
		t.Fatalf("user_code mismatch: got %q, want %q", gotCode, "WXYZ-9876")
	}
}

func TestScreenCollectsOSC8HyperlinksAcrossSplitChunks(t *testing.T) {
	sc := NewScreen(DefaultCols, DefaultRows)
	defer sc.Close()

	belURL := "https://auth.example.test/bel?token=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	stURL := "https://auth.example.test/st?token=fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	stream := "Open \x1b]8;id=1;" + belURL + "\x07link1\x1b]8;;\x07 and \x1b]8;;" + stURL + "\x1b\\link2\x1b]8;;\x1b\\"
	// Feed in tiny 7-byte chunks to verify incremental OSC 8 parsing across chunk boundaries.
	for i := 0; i < len(stream); i += 7 {
		end := min(i+7, len(stream))
		_, _ = sc.Write([]byte(stream[i:end]))
	}

	links := sc.Links()
	if len(links) != 2 || links[0] != belURL || links[1] != stURL {
		t.Fatalf("unexpected OSC 8 links: %v", links)
	}
	if got := sc.ExtractURL(nil, ""); got != stURL {
		t.Fatalf("ExtractURL = %q, want %q", got, stURL)
	}
}

func TestBrowserShimCapturesURLAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim test runs on unix")
	}
	shim, err := newBrowserShim()
	if err != nil {
		t.Fatalf("newBrowserShim: %v", err)
	}
	dir := shim.dir

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan string, 2)
	go shim.Watch(ctx, ch)

	want := "https://auth.example.test/shim?state=topsecret-999"
	cmd := exec.Command(shim.Path(), want)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run shim: %v (%s)", err, out)
	}

	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("shim captured %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shim URL")
	}

	cancel()
	shim.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected shim dir %s to be removed on Close", dir)
	}
}

// Watch hands on each complete line once, as the Windows shim writes it (quoted, CRLF),
// and waits for a line still being written.
func TestBrowserShimWatchReadsEachCompleteLineOnce(t *testing.T) {
	shim, err := newBrowserShim()
	if err != nil {
		t.Fatalf("newBrowserShim: %v", err)
	}
	defer shim.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan string, 4)
	go shim.Watch(ctx, ch)

	appendURL := func(s string) {
		f, err := os.OpenFile(shim.urlFile, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	next := func() string {
		select {
		case u := <-ch:
			return u
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for a URL")
			return ""
		}
	}
	appendURL("\"https://a.example.test/1?x=1&y=2\"\r\n\"https://a.example.test/")
	if got := next(); got != "https://a.example.test/1?x=1&y=2" {
		t.Fatalf("first = %q", got)
	}
	appendURL("2\"\r\n")
	if got := next(); got != "https://a.example.test/2" {
		t.Fatalf("second = %q", got)
	}
	select {
	case u := <-ch:
		t.Fatalf("a URL was sent twice: %q", u)
	case <-time.After(200 * time.Millisecond):
	}
}
