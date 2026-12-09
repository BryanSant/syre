package controller

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// fakeBrowserKeys is a browser subscription's key pair (p256dh public key, auth secret).
func fakeBrowserKeys(t *testing.T) (p256dh, auth string) {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 16)
	_, _ = rand.Read(secret)
	return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(secret)
}

// pushRecorder stands in for the push service: it records what was sent.
type pushRecorder struct {
	mu   sync.Mutex
	sent []map[string]any // payload notification + topic/urgency/endpoint
	code int
}

func (r *pushRecorder) send(_ context.Context, payload []byte, s *webpush.Subscription, o *webpush.Options) (*http.Response, error) {
	var n map[string]any
	if err := json.Unmarshal(payload, &n); err != nil || n == nil {
		n = map[string]any{}
	}
	n["_topic"], n["_urgency"], n["_endpoint"] = o.Topic, string(o.Urgency), s.Endpoint
	r.mu.Lock()
	r.sent = append(r.sent, n)
	code := r.code
	r.mu.Unlock()
	if code == 0 {
		code = http.StatusCreated
	}
	return &http.Response{StatusCode: code, Body: http.NoBody}, nil
}

func (r *pushRecorder) all() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]any(nil), r.sent...)
}

func subscribe(t *testing.T, cs *chatServer, endpoint string, prefs map[string]any) {
	t.Helper()
	p256, auth := fakeBrowserKeys(t)
	body := map[string]any{"endpoint": endpoint, "keys": map[string]any{"p256dh": p256, "auth": auth}}
	if prefs != nil {
		body["prefs"] = prefs
	}
	if code, raw := cs.api(t, "POST", "/api/push/subscriptions", body); code != 200 {
		t.Fatalf("subscribe: %d %s", code, raw)
	}
}

// A real, encrypted push reaches the push service with VAPID auth and the session's topic.
func TestPushTestNotificationIsEncryptedWithVAPID(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	var got *http.Request
	var gotBody []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		gotBody = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(gotBody)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cs.h.push.send = func(ctx context.Context, payload []byte, s *webpush.Subscription, o *webpush.Options) (*http.Response, error) {
		o.HTTPClient = srv.Client()
		return webpush.SendNotificationWithContext(ctx, payload, s, o)
	}
	code, raw := cs.api(t, "GET", "/api/push", nil)
	var cfg struct {
		PublicKey string `json:"public_key"`
	}
	if code != 200 || json.Unmarshal(raw, &cfg) != nil || cfg.PublicKey == "" {
		t.Fatalf("config: %d %s", code, raw)
	}
	// The key pair is made once and kept.
	_, raw2 := cs.api(t, "GET", "/api/push", nil)
	if !strings.Contains(string(raw2), cfg.PublicKey) {
		t.Fatal("VAPID key changed between calls")
	}
	if code, _ := cs.api(t, "POST", "/api/push/test", nil); code != http.StatusConflict {
		t.Fatalf("test without a subscription: %d", code)
	}
	subscribe(t, cs, srv.URL+"/push/abc", nil)
	code, raw = cs.api(t, "POST", "/api/push/test", nil)
	if code != 200 || !strings.Contains(string(raw), `"sent":1`) {
		t.Fatalf("test: %d %s", code, raw)
	}
	if got == nil || got.Header.Get("Content-Encoding") != "aes128gcm" || !strings.HasPrefix(got.Header.Get("Authorization"), "vapid t=") ||
		!strings.Contains(got.Header.Get("Authorization"), "k="+cfg.PublicKey) || got.Header.Get("TTL") == "" || len(gotBody) == 0 {
		t.Fatalf("push request: %+v", got.Header)
	}
	if strings.Contains(string(gotBody), "Notifications work") {
		t.Fatal("payload sent in the clear")
	}
}

func TestPushRoutingPrefsPresenceAndGoneSubscriptions(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	rec := &pushRecorder{}
	cs.h.push.send = rec.send
	ctx := context.Background()
	subscribe(t, cs, "https://push.example/one", nil)
	// A task waits: one push, high urgency, opening the session, tagged per session.
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-1", SID: "tpush1", Agent: "claude", Title: "Fix the cache", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.h.setTaskStatus(ctx, "t-1", protocol.TaskStatusWaitingInput, "", "", nil, cause.Scheduler); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "push", func() bool { return len(rec.all()) == 1 })
	n := rec.all()[0]
	if n["title"] != "Fix the cache waits for you" || n["_urgency"] != "high" || n["tag"] != "session:t-1" || n["_topic"] == "" ||
		n["url"] != "/work/tpush1" || n["icon"] != "/logo.svg" || n["badge"] != "/logo.svg" || n["renotify"] != true {
		t.Fatalf("waiting push: %+v", n)
	}
	// Scratch sessions and shells never push.
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-2", SID: "tpush2", Agent: "shell", Status: protocol.TaskStatusRunning})
	_, _ = cs.h.setTaskStatus(ctx, "t-2", protocol.TaskStatusFailed, "", "", nil, cause.Scheduler)
	// Completed is switched off on this device.
	if code, _ := cs.api(t, "PUT", "/api/push/prefs", map[string]any{"off": []string{"completed"}}); code != 200 {
		t.Fatal("prefs")
	}
	// A witness: another device's subscription, sorted after this one, that wants
	// everything. Each notification reaches the subscriptions in order, so its push
	// shows this device's turn was decided.
	const witness = "https://push.example/witness"
	wp256, wauth := fakeBrowserKeys(t)
	if err := cs.st.UpsertPushSubscription(ctx, store.PushSubscription{Endpoint: witness, DeviceID: "witness-device", P256DH: wp256, Auth: wauth,
		CreatedAt: time.Now().UTC().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	pushedTo := func(endpoint, tag string) int {
		n := 0
		for _, m := range rec.all() {
			if m["_endpoint"] == endpoint && (tag == "" || m["tag"] == tag) {
				n++
			}
		}
		return n
	}
	_, _ = cs.h.setTaskStatus(ctx, "t-1", protocol.TaskStatusCompleted, "", "", nil, cause.Scheduler)
	waitFor(t, 10*time.Second, "the witness's completed push", func() bool { return pushedTo(witness, "session:t-1") == 1 })
	if pushedTo("https://push.example/one", "") != 1 {
		t.Fatalf("pushed anyway: %+v", rec.all())
	}
	// A visible, focused page on the device shows the alert itself: no push.
	c := &browserClient{deviceID: "", foreground: true, cancel: func() {}, ctx: context.Background(), sendCh: make(chan wsFrame, 64),
		subs: map[string]bool{}, chatSubs: map[string]bool{}}
	cs.h.mu.Lock()
	cs.h.clients[c] = struct{}{}
	cs.h.mu.Unlock()
	t.Cleanup(func() {
		cs.h.mu.Lock()
		delete(cs.h.clients, c)
		cs.h.mu.Unlock()
	})
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-3", SID: "tpush3", Agent: "claude", Status: protocol.TaskStatusRunning})
	_, _ = cs.h.setTaskStatus(ctx, "t-3", protocol.TaskStatusFailed, "", "", nil, cause.Scheduler)
	waitFor(t, 10*time.Second, "the witness's failed push", func() bool { return pushedTo(witness, "session:t-3") == 1 })
	if pushedTo("https://push.example/one", "") != 1 {
		t.Fatalf("pushed to a foreground device: %+v", rec.all())
	}
	cs.h.mu.Lock()
	delete(cs.h.clients, c)
	cs.h.mu.Unlock()
	// The push service says the subscription is gone: it is dropped.
	rec.mu.Lock()
	rec.code = http.StatusGone
	rec.mu.Unlock()
	_ = cs.st.CreateTask(ctx, store.Task{ID: "t-4", SID: "tpush4", Agent: "claude", Status: protocol.TaskStatusRunning})
	_, _ = cs.h.setTaskStatus(ctx, "t-4", protocol.TaskStatusFailed, "", "", nil, cause.Scheduler)
	waitFor(t, 3*time.Second, "gone subscription dropped", func() bool {
		subs, _ := cs.st.ListPushSubscriptions(ctx)
		return len(subs) == 0
	})
}

func TestPushPayload(t *testing.T) {
	t.Parallel()
	raw, err := pushPayload(pushMessage{
		Title: "Fix the cache waits for you",
		Body:  "Needs approval",
		URL:   "/work/tpush1",
		Tag:   "session:t-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if _, nested := got["notification"]; nested {
		t.Fatalf("expected flat payload, got nested: %s", raw)
	}
	if got["title"] != "Fix the cache waits for you" || got["body"] != "Needs approval" ||
		got["icon"] != "/logo.svg" || got["badge"] != "/logo.svg" ||
		got["tag"] != "session:t-1" || got["renotify"] != true || got["url"] != "/work/tpush1" {
		t.Fatalf("tagged payload: %s", raw)
	}

	rawNoTag, err := pushPayload(pushMessage{
		Title: "Syre",
		Body:  "Ready",
		URL:   "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotNoTag map[string]any
	if err := json.Unmarshal(rawNoTag, &gotNoTag); err != nil {
		t.Fatalf("unmarshal %s: %v", rawNoTag, err)
	}
	if _, hasTag := gotNoTag["tag"]; hasTag {
		t.Fatalf("expected tag omitted: %s", rawNoTag)
	}
	if _, hasRenotify := gotNoTag["renotify"]; hasRenotify {
		t.Fatalf("expected renotify omitted: %s", rawNoTag)
	}
	if gotNoTag["title"] != "Syre" || gotNoTag["body"] != "Ready" ||
		gotNoTag["icon"] != "/logo.svg" || gotNoTag["badge"] != "/logo.svg" || gotNoTag["url"] != "/" {
		t.Fatalf("untagged payload: %s", rawNoTag)
	}
}

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestPushQuestionsP1AtOnceOthersAfterThreshold(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	rec := &pushRecorder{}
	cs.h.push.send = rec.send
	ctx := context.Background()
	subscribe(t, cs, "https://push.example/q", nil)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Urgent", Priority: "P1", Status: store.IssueStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{ID: "c-p1", SID: "cp1x", Backend: store.ChatBackendAgent, IssueID: tk.ID, Status: protocol.ChatStatusWorking, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	mk := func(chatID, prompt string, since time.Time) {
		t.Helper()
		if _, err := cs.st.CreateQuestion(ctx, store.Question{ChatID: chatID, Kind: "decision", Source: store.QuestionSourceAskUser, Prompt: prompt,
			Status: store.QuestionOpen, BlockedSince: since, CreatedAt: since, UpdatedAt: since}); err != nil {
			t.Fatal(err)
		}
	}
	mk("c-p1", "Ship the hotfix now?", now)            // P1: at once
	mk("c-other", "Rename the module?", now)           // fresh, not P1: waits
	mk("c-old", "Which DB?", now.Add(-20*time.Minute)) // blocked 20 min: due
	if n := cs.h.pushQuestionSweep(ctx, now); n != 2 {
		t.Fatalf("pushed %d questions, want 2", n)
	}
	waitFor(t, 3*time.Second, "question pushes", func() bool { return len(rec.all()) == 2 })
	titles := asJSON(rec.all())
	if !strings.Contains(titles, "P1: a question waits for you") || !strings.Contains(titles, "Ship the hotfix now?") || !strings.Contains(titles, "Which DB?") {
		t.Fatalf("pushes: %s", titles)
	}
	// Once each: a second sweep pushes nothing new until the fresh one is due.
	if n := cs.h.pushQuestionSweep(ctx, now.Add(time.Minute)); n != 0 {
		t.Fatalf("re-pushed %d", n)
	}
	if n := cs.h.pushQuestionSweep(ctx, now.Add(16*time.Minute)); n != 1 {
		t.Fatalf("the fresh question after the threshold: %d", n)
	}
	// A restarted hub (nothing in memory) does not push them again.
	cs.h.pushedQuestions.mu.Lock()
	cs.h.pushedQuestions.sent, cs.h.pushedQuestions.loaded = nil, false
	cs.h.pushedQuestions.mu.Unlock()
	if n := cs.h.pushQuestionSweep(ctx, now.Add(17*time.Minute)); n != 0 {
		t.Fatalf("re-pushed %d after a restart", n)
	}
}

func TestRevokedDeviceLosesItsSubscriptions(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	now := time.Now().UTC()
	d, err := cs.st.CreateDevice(ctx, store.Device{Name: "phone", Kind: "phone", SecretHash: "h1", CreatedAt: now, LastUsedAt: now, ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	p256, auth := fakeBrowserKeys(t)
	_ = cs.st.UpsertPushSubscription(ctx, store.PushSubscription{Endpoint: "https://push.example/phone", DeviceID: d.ID, P256DH: p256, Auth: auth})
	if _, err := cs.srv.revokeDevice(ctx, d, "Revoked"); err != nil {
		t.Fatal(err)
	}
	if subs, _ := cs.st.ListDevicePushSubscriptions(ctx, d.ID); len(subs) != 0 {
		t.Fatalf("subscriptions left: %+v", subs)
	}
}

// The desktop app (SYR-MAZXQ) subscribes with a syre-desktop: endpoint and no keys; the
// hub delivers over the device's own sockets, honors its prefs and presence, and says
// when the app isn't running.
func TestDesktopSubscriptionDeliversOverTheDevicesSocket(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	rec := &pushRecorder{}
	cs.h.push.send = rec.send
	ctx := context.Background()
	if code, raw := cs.api(t, "POST", "/api/push/subscriptions", map[string]any{"endpoint": "syre-desktop:abc123"}); code != 200 {
		t.Fatalf("desktop subscribe: %d %s", code, raw)
	}
	for _, bad := range []string{"syre-desktop:", "http://push.example/x", "syre-desktop:a b"} {
		if code, _ := cs.api(t, "POST", "/api/push/subscriptions", map[string]any{"endpoint": bad}); code != http.StatusBadRequest {
			t.Fatalf("%q accepted: %d", bad, code)
		}
	}
	// No app running: the test notification is not delivered, and the reason is kept.
	if code, raw := cs.api(t, "POST", "/api/push/test", nil); code != 200 || !strings.Contains(string(raw), `"sent":0`) {
		t.Fatalf("test with no app: %d %s", code, raw)
	}
	subs, _ := cs.st.ListPushSubscriptions(ctx)
	if len(subs) != 1 || subs[0].LastError != "the Syre app is not running" {
		t.Fatalf("subscriptions: %+v", subs)
	}
	c := &browserClient{deviceID: "", cancel: func() {}, ctx: context.Background(), sendCh: make(chan wsFrame, 64),
		subs: map[string]bool{}, chatSubs: map[string]bool{}}
	cs.h.mu.Lock()
	cs.h.clients[c] = struct{}{}
	cs.h.mu.Unlock()
	t.Cleanup(func() {
		cs.h.mu.Lock()
		delete(cs.h.clients, c)
		cs.h.mu.Unlock()
	})
	// next returns the next notification frame, skipping the fleet broadcasts.
	next := func(wait time.Duration) map[string]any {
		t.Helper()
		deadline := time.After(wait)
		for {
			select {
			case f := <-c.sendCh:
				var env struct {
					Type    string         `json:"type"`
					Payload map[string]any `json:"payload"`
				}
				if err := json.Unmarshal(f.data, &env); err != nil {
					t.Fatalf("frame %s: %v", f.data, err)
				}
				if env.Type == "notification" {
					return env.Payload
				}
			case <-deadline:
				return nil
			}
		}
	}
	if code, raw := cs.api(t, "POST", "/api/push/test", nil); code != 200 || !strings.Contains(string(raw), `"sent":1`) {
		t.Fatalf("test: %d %s", code, raw)
	}
	if n := next(3 * time.Second); n["title"] != "Syre" || n["url"] != "/" {
		t.Fatalf("test notification: %+v", n)
	}
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-1", SID: "tdesk1", Agent: "claude", Title: "Fix the cache", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.h.setTaskStatus(ctx, "t-1", protocol.TaskStatusWaitingInput, "", "", nil, cause.Scheduler); err != nil {
		t.Fatal(err)
	}
	if n := next(3 * time.Second); n["category"] != "waiting" || n["url"] != "/work/tdesk1" || n["tag"] != "session:t-1" {
		t.Fatalf("waiting: %+v", n)
	}
	// The window is focused: it shows alerts itself.
	c.mu.Lock()
	c.foreground = true
	c.mu.Unlock()
	_, _ = cs.h.setTaskStatus(ctx, "t-1", protocol.TaskStatusFailed, "", "", nil, cause.Scheduler)
	if n := next(300 * time.Millisecond); n != nil {
		t.Fatalf("delivered to a focused window: %+v", n)
	}
	if len(rec.all()) != 0 {
		t.Fatalf("Web Push used for a desktop subscription: %+v", rec.all())
	}
}

// The footer orders agents by use (SYR-EJN4F): sessions started in the last 14 days
// (no shells, no scratch) plus the user's agent-chat turns.
func TestAgentUseCountsSessionsAndChatTurns(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for i, tk := range []store.Task{
		{ID: "t-1", SID: "tu1", Agent: "claude", Status: protocol.TaskStatusRunning, CreatedAt: now},
		{ID: "t-2", SID: "tu2", Agent: "claude", Status: protocol.TaskStatusRunning, CreatedAt: now},
		{ID: "t-3", SID: "tu3", Agent: "codex", Status: protocol.TaskStatusRunning, CreatedAt: now.Add(-20 * 24 * time.Hour)},
		{ID: "t-4", SID: "tu4", Agent: "shell", Status: protocol.TaskStatusRunning, CreatedAt: now},
		{ID: "t-5", SID: "tu5", Agent: "grok", Origin: "scratch", Status: protocol.TaskStatusRunning, CreatedAt: now},
	} {
		if err := cs.st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("task %d: %v", i, err)
		}
	}
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{ID: "c-1", SID: "cu1", Backend: store.ChatBackendAgent, Agent: "agy", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"user", "assistant", "user", "user"} {
		if _, err := cs.st.AppendChatMessage(ctx, store.ChatMessage{SessionID: "c-1", Role: role, Content: "x", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	code, raw := cs.api(t, "GET", "/api/usage/agents", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	var got struct {
		Days   int            `json:"days"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Days != 14 || got.Counts["claude"] != 2 || got.Counts["agy"] != 3 || got.Counts["codex"] != 0 || got.Counts["shell"] != 0 || got.Counts["grok"] != 0 {
		t.Fatalf("counts %s", raw)
	}
}

// A caller with no device (recovery key, Tailscale, --no-auth) reaches only the
// device-less subscriptions, never a device's.
func TestDevicelessPushCallerLeavesDevicesAlone(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.push.send = (&pushRecorder{}).send
	ctx := context.Background()
	now := time.Now().UTC()
	d, err := cs.st.CreateDevice(ctx, store.Device{Name: "phone", Kind: "phone", SecretHash: "h1", CreatedAt: now, LastUsedAt: now, ExpiresAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	p256, auth := fakeBrowserKeys(t)
	const ep = "https://push.example/phone"
	if err := cs.st.UpsertPushSubscription(ctx, store.PushSubscription{Endpoint: ep, DeviceID: d.ID, P256DH: p256, Auth: auth, PrefsJSON: `{"tasks":true}`}); err != nil {
		t.Fatal(err)
	}
	if code, raw := cs.api(t, "GET", "/api/push", nil); code != 200 || strings.Contains(string(raw), ep) {
		t.Fatalf("GET /api/push: %d %s", code, raw)
	}
	if code, raw := cs.api(t, "PUT", "/api/push/prefs", map[string]any{"tasks": false}); code != 200 {
		t.Fatalf("prefs: %d %s", code, raw)
	}
	if code, _ := cs.api(t, "POST", "/api/push/test", nil); code != http.StatusConflict {
		t.Fatalf("test reached another device's subscription: %d", code)
	}
	if code, raw := cs.api(t, "DELETE", "/api/push/subscriptions", map[string]any{"endpoint": ep}); code != 200 {
		t.Fatalf("unsubscribe: %d %s", code, raw)
	}
	subs, _ := cs.st.ListDevicePushSubscriptions(ctx, d.ID)
	if len(subs) != 1 || subs[0].PrefsJSON != `{"tasks":true}` {
		t.Fatalf("the device's subscription was changed: %+v", subs)
	}
}

// A long first line is cut on a character boundary, so the push still marshals.
func TestPushTextIsCutOnRunes(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 159) + "é" + strings.Repeat("b", 10)
	if got := textutil.EllipsizeRunes(textutil.FirstLine(long), 160); !utf8.ValidString(got) || got != strings.Repeat("a", 159)+"…" {

		t.Fatalf("pushFirstLine = %q", got)
	}
	if got := cleanLabel(strings.Repeat("a", 63)+"日本", "def"); !utf8.ValidString(got) || got != strings.Repeat("a", 63)+"日" {
		t.Fatalf("cleanLabel = %q", got)
	}
	if got := shortErr(errors.New(strings.Repeat("x", 199) + "ü!")); !utf8.ValidString(got) {
		t.Fatalf("shortErr = %q", got)
	}
}
