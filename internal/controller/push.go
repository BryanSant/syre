package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// pushPart is the Web Push state (VAPID keys) and the questions it escalates
// (push_events.go). publicURL is the hub's public URL, the VAPID contact.
type pushPart struct {
	push            pushState
	pushedQuestions pushQuestions
	publicURL       string
}

// start runs the loop that escalates questions that block too long.
func (*pushPart) start(h *Hub) { h.goBackground(h.pushQuestionsLoop) }

// Web Push (SYR-Z15J6): the hub notifies every signed-in device that subscribed, desktop
// or phone, with no Syre page open. VAPID keys are generated once and kept in the hub's
// settings. A device whose Syre page is visible and focused shows the alert itself and
// gets no push; repeats for one session collapse (one topic per session).

// Browser presence (hub-local): {"visible": bool, "focused": bool}.
const msgPresence = "presence"

// The desktop app (SYR-MAZXQ) has no push service behind its web view: it subscribes
// with an endpoint "syre-desktop:<id>" and no keys, and the hub delivers each
// notification over that device's own sockets as a "notification" message
// ({category, title, body, url, tag}), which the app shows natively. The app keeps its
// page running while its window is closed, so the socket stays up. Categories, quiet
// hours, presence and the test button work as for Web Push.
const (
	desktopEndpointPrefix = "syre-desktop:"
	msgNotification       = "notification"
)

// isDesktopEndpoint reports whether endpoint is a desktop app's subscription.
func isDesktopEndpoint(endpoint string) bool {
	id, ok := strings.CutPrefix(endpoint, desktopEndpointPrefix)
	return ok && id != "" && len(id) <= 64 && !strings.ContainsAny(id, " \t\r\n")
}

// desktopNotification is the "notification" message the desktop app receives.
type desktopNotification struct {
	Category PushCategory `json:"category"`
	Title    string       `json:"title"`
	Body     string       `json:"body"`
	URL      string       `json:"url"`
	Tag      string       `json:"tag,omitempty"`
}

// deliverDesktop sends m to every socket of the device (deviceID "": the sockets signed
// in without a device, as with --no-auth); it reports how many got it. Only the desktop
// app acts on the message.
func (h *Hub) deliverDesktop(deviceID string, m pushMessage) int {
	h.mu.RLock()
	var targets []*browserClient
	for c := range h.clients {
		if c.deviceID == deviceID {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range targets {
		h.sendBrowserJSON(c, msgNotification, desktopNotification{Category: m.Category, Title: m.Title, Body: m.Body, URL: m.URL, Tag: m.Tag})
	}
	return len(targets)
}

type presencePayload struct {
	Visible bool `json:"visible"`
	Focused bool `json:"focused"`
}

// PushCategory is the kind of a notification; a device can switch each off.
type PushCategory string

const (
	PushWaiting   PushCategory = "waiting"   // a session waits for you
	PushQuestion  PushCategory = "question"  // a P1 question, or one blocked too long
	PushFailed    PushCategory = "failed"    // a session failed
	PushCompleted PushCategory = "completed" // a session finished
	// PushTest is POST /api/push/test's notification (never switched off).
	PushTest PushCategory = "test"
)

// PushPrefs are a device's notification choices.
type PushPrefs struct {
	// Off lists the categories switched off (all are on by default).
	Off []PushCategory `json:"off,omitempty"`
	// Quiet is a daily window with no notifications, in TimeZone.
	Quiet *protocol.QuietWindow `json:"quiet,omitzero"`
	// TimeZone is an IANA name for Quiet.
	TimeZone string `json:"time_zone,omitempty"`
}

func (p PushPrefs) wants(category PushCategory, now time.Time) bool {
	for _, c := range p.Off {
		if c == category {
			return false
		}
	}
	if p.Quiet != nil && p.TimeZone != "" {
		mp := &protocol.MachinePolicy{QuietHours: []protocol.QuietWindow{*p.Quiet}, TimeZone: p.TimeZone}
		if _, quiet := policy.InQuietHours(mp, now); quiet {
			return false
		}
	}
	return true
}

// pushMessage is one notification.
type pushMessage struct {
	Category PushCategory
	Title    string
	Body     string
	// URL opens when the notification is clicked (a path in the PWA).
	URL string
	// Tag collapses repeats about the same thing ("session:<id>").
	Tag     string
	Urgency webpush.Urgency
}

// Settings keys of the VAPID key pair. The private key is sealed for its key.
const (
	settingVAPIDPublic  = "push_vapid_public"
	settingVAPIDPrivate = "push_vapid_private"
)

type pushState struct {
	mu   sync.Mutex
	pub  string
	priv string
	// send is webpush.SendNotificationWithContext (tests replace it).
	send func(ctx context.Context, payload []byte, s *webpush.Subscription, o *webpush.Options) (*http.Response, error)
}

// vapidKeys returns the hub's VAPID keys, generating and storing them on first use. The
// private key is stored sealed.
func (h *Hub) vapidKeys(ctx context.Context) (pub, priv string, err error) {
	h.push.mu.Lock()
	defer h.push.mu.Unlock()
	if h.push.pub != "" {
		return h.push.pub, h.push.priv, nil
	}
	if h.secretBox == nil {
		return "", "", errors.New("push notifications need the hub's secret key")
	}
	rec := secrets.Setting(settingVAPIDPrivate)
	kv, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return "", "", err
	}
	pub = kv[settingVAPIDPublic]
	if priv, err = h.secretBox.Open(rec, kv[settingVAPIDPrivate]); err != nil {
		return "", "", fmt.Errorf("open the push signing key: %w", err)
	}
	if pub == "" || priv == "" {
		priv, pub, err = webpush.GenerateVAPIDKeys()
		if err != nil {
			return "", "", err
		}
		sealed, err := h.secretBox.Seal(rec, priv)
		if err != nil {
			return "", "", err
		}
		if err := h.store.SetSettings(ctx, map[string]string{settingVAPIDPublic: pub, settingVAPIDPrivate: sealed}); err != nil {
			return "", "", err
		}
	}
	h.push.pub, h.push.priv = pub, priv
	return pub, priv, nil
}

// deviceForeground reports whether a page of the device is visible and focused.
func (h *Hub) deviceForeground(deviceID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if c.deviceID != deviceID {
			continue
		}
		c.mu.Lock()
		fg := c.foreground
		c.mu.Unlock()
		if fg {
			return true
		}
	}
	return false
}

// pushTopic makes a tag a Web Push topic: at most 32 URL-safe characters.
func pushTopic(tag string) string {
	if tag == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tag))
	return hex.EncodeToString(sum[:16])
}

// pushNotificationPayload is the flat JSON payload consumed by the PWA service worker
// (web/src/sw.ts): clicking the notification focuses or opens URL.
type pushNotificationPayload struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Icon     string `json:"icon"`
	Badge    string `json:"badge"`
	Tag      string `json:"tag,omitempty"`
	Renotify bool   `json:"renotify,omitzero"`
	URL      string `json:"url"`
}

func pushPayload(m pushMessage) ([]byte, error) {
	return json.Marshal(pushNotificationPayload{
		Title:    m.Title,
		Body:     m.Body,
		Icon:     "/logo.svg",
		Badge:    "/logo.svg",
		Tag:      m.Tag,
		Renotify: m.Tag != "",
		URL:      m.URL,
	})
}

// notifyDevices sends m to every subscribed device that wants it, in the background.
// Devices with a visible, focused Syre page are skipped: the page shows the alert.
func (h *Hub) notifyDevices(m pushMessage) {
	h.goBackground(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		subs, err := h.store.ListPushSubscriptions(ctx)
		if err != nil || len(subs) == 0 {
			return
		}
		now := time.Now()
		for _, s := range subs {
			var prefs PushPrefs
			_ = json.Unmarshal([]byte(s.PrefsJSON), &prefs)
			if !prefs.wants(m.Category, now) || h.deviceForeground(s.DeviceID) {
				continue
			}
			h.sendPush(ctx, s, m)
		}
	})
}

// sendPush delivers one notification to one subscription; a gone subscription
// (404/410) is deleted. It reports whether the push service accepted it.
func (h *Hub) sendPush(ctx context.Context, s store.PushSubscription, m pushMessage) bool {
	if isDesktopEndpoint(s.Endpoint) {
		if h.deliverDesktop(s.DeviceID, m) == 0 {
			_ = h.store.RecordPushResult(ctx, s.Endpoint, time.Now().UTC(), "the Syre app is not running")
			return false
		}
		_ = h.store.RecordPushResult(ctx, s.Endpoint, time.Now().UTC(), "")
		return true
	}
	pub, priv, err := h.vapidKeys(ctx)
	if err != nil {
		h.logger.Warn("push: no VAPID keys", "err", err)
		return false
	}
	payload, err := pushPayload(m)
	if err != nil {
		return false
	}
	send := h.push.send
	if send == nil {
		send = webpush.SendNotificationWithContext
	}
	urgency := m.Urgency
	if urgency == "" {
		urgency = webpush.UrgencyNormal
	}
	resp, err := send(ctx, payload, &webpush.Subscription{Endpoint: s.Endpoint, Keys: webpush.Keys{P256dh: s.P256DH, Auth: s.Auth}},
		&webpush.Options{Subscriber: h.pushSubscriber(), VAPIDPublicKey: pub, VAPIDPrivateKey: priv, TTL: 24 * 60 * 60,
			Urgency: urgency, Topic: pushTopic(m.Tag)})
	if err != nil {
		_ = h.store.RecordPushResult(ctx, s.Endpoint, time.Now().UTC(), "send failed: "+shortErr(err))
		return false
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		_ = h.store.DeletePushSubscription(ctx, s.Endpoint)
		return false
	case resp.StatusCode/100 == 2:
		_ = h.store.RecordPushResult(ctx, s.Endpoint, time.Now().UTC(), "")
		return true
	default:
		_ = h.store.RecordPushResult(ctx, s.Endpoint, time.Now().UTC(), fmt.Sprintf("push service answered %d", resp.StatusCode))
		return false
	}
}

func shortErr(err error) string {
	return textutil.EllipsizeRunes(err.Error(), 200)
}

// pushSubscriber is the VAPID contact: the hub's public URL, else a neutral one (no
// personal address).
func (h *Hub) pushSubscriber() string {
	if h.publicURL != "" && strings.HasPrefix(h.publicURL, "https://") {
		return h.publicURL
	}
	return "https://syre.invalid"
}

// --- REST ------------------------------------------------------------------------------

// handlePushConfig serves GET /api/push: the VAPID public key and this device's
// subscriptions and prefs.
func (s *Server) handlePushConfig(w http.ResponseWriter, r *http.Request) {
	pub, _, err := s.hub.vapidKeys(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	subs, _ := s.store.ListDevicePushSubscriptions(r.Context(), identityFrom(r.Context()).DeviceID())
	prefs := PushPrefs{}
	endpoints := []string{}
	for _, sub := range subs {
		endpoints = append(endpoints, sub.Endpoint)
		_ = json.Unmarshal([]byte(sub.PrefsJSON), &prefs)
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"public_key": pub, "endpoints": endpoints, "prefs": prefs})
}

// handlePushSubscribe serves POST /api/push/subscriptions {endpoint, keys:{p256dh,auth}, prefs}.
// The desktop app subscribes with a syre-desktop: endpoint and no keys.
func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Prefs *PushPrefs `json:"prefs"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	desktop := isDesktopEndpoint(body.Endpoint)
	if !desktop && (!strings.HasPrefix(body.Endpoint, "https://") || body.Keys.P256DH == "" || body.Keys.Auth == "") {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "a push subscription needs an https endpoint and its keys"})
		return
	}
	prefs := PushPrefs{}
	if body.Prefs != nil {
		prefs = *body.Prefs
	}
	raw, _ := json.Marshal(prefs)
	sub := store.PushSubscription{Endpoint: body.Endpoint, DeviceID: identityFrom(r.Context()).DeviceID(), P256DH: body.Keys.P256DH,
		Auth: body.Keys.Auth, PrefsJSON: string(raw), UserAgent: shortUA(r.UserAgent())}
	if err := s.store.UpsertPushSubscription(r.Context(), sub); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePushUnsubscribe serves DELETE /api/push/subscriptions {endpoint}: only this
// device's own.
func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Endpoint string `json:"endpoint"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	subs, _ := s.store.ListDevicePushSubscriptions(r.Context(), identityFrom(r.Context()).DeviceID())
	for _, sub := range subs {
		if sub.Endpoint == body.Endpoint {
			_ = s.store.DeletePushSubscription(r.Context(), sub.Endpoint)
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handlePushPrefs serves PUT /api/push/prefs: this device's categories and quiet hours.
func (s *Server) handlePushPrefs(w http.ResponseWriter, r *http.Request) {
	var prefs PushPrefs
	if !hubapi.DecodeJSON(w, r, &prefs) {
		return
	}
	if prefs.Quiet != nil {
		if _, err := time.LoadLocation(prefs.TimeZone); err != nil || prefs.TimeZone == "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "quiet hours need a time zone (an IANA name)"})
			return
		}
	}
	raw, _ := json.Marshal(prefs)
	subs, _ := s.store.ListDevicePushSubscriptions(r.Context(), identityFrom(r.Context()).DeviceID())
	for _, sub := range subs {
		sub.PrefsJSON = string(raw)
		_ = s.store.UpsertPushSubscription(r.Context(), sub)
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "prefs": prefs})
}

// handlePushTest serves POST /api/push/test: a test notification to this device's
// subscriptions, whatever its prefs and presence.
func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	subs, err := s.store.ListDevicePushSubscriptions(r.Context(), identityFrom(r.Context()).DeviceID())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(subs) == 0 {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "this device has not turned on notifications"})
		return
	}
	sent := 0
	for _, sub := range subs {
		if s.hub.sendPush(r.Context(), sub, pushMessage{Category: PushTest, Title: "Syre", Body: "Notifications work on this device.", URL: "/", Tag: "test"}) {
			sent++
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"sent": sent, "subscriptions": len(subs)})
}

func shortUA(ua string) string {
	return textutil.TruncateBytes(ua, 200)

}

// registerPushRoutes registers the Web Push routes.
func (s *Server) registerPushRoutes() {
	s.mux.Handle("GET /api/push", s.requireBrowserAuth(http.HandlerFunc(s.handlePushConfig)))
	s.mux.Handle("POST /api/push/subscriptions", s.requireBrowserAuth(http.HandlerFunc(s.handlePushSubscribe)))
	s.mux.Handle("DELETE /api/push/subscriptions", s.requireBrowserAuth(http.HandlerFunc(s.handlePushUnsubscribe)))
	s.mux.Handle("PUT /api/push/prefs", s.requireBrowserAuth(http.HandlerFunc(s.handlePushPrefs)))
	s.mux.Handle("POST /api/push/test", s.requireBrowserAuth(http.HandlerFunc(s.handlePushTest)))
}
