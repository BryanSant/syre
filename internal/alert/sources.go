package alert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// Source reads what fires now in one alerting system. Alertmanager, Datadog and Grafana
// each implement it; a poll is one call (or a few pages), and an error changes nothing.
type Source interface {
	Firing(ctx context.Context) ([]Alert, error)
}

// Credentials are what a source signs in with (sealed at rest, never shown).
type Credentials struct {
	// Username and Password: Alertmanager behind Basic authentication.
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Token: a bearer token (Alertmanager behind a proxy, a Grafana service account).
	Token string `json:"token,omitempty"`
	// APIKey and AppKey: Datadog's.
	APIKey string `json:"api_key,omitempty"`
	AppKey string `json:"app_key,omitempty"`
}

// String never shows a secret.
func (c Credentials) String() string { return "alert.Credentials{…}" }

// NewSource is the poller of kind at baseURL, signing in with creds, sending with hc.
func NewSource(kind SourceKind, baseURL string, creds Credentials, hc *http.Client) (Source, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: url %q is not an http(s) URL", ErrInvalid, baseURL)
	}
	c := apiClient{base: u, creds: creds, hc: hc}
	switch kind {
	case KindAlertmanager:
		return alertmanager{c}, nil
	case KindDatadog:
		if creds.APIKey == "" || creds.AppKey == "" {
			return nil, fmt.Errorf("%w: Datadog needs an API key and an application key", ErrInvalid)
		}
		return datadog{c}, nil
	case KindGrafana:
		if creds.Token == "" {
			return nil, fmt.Errorf("%w: Grafana needs a service account token", ErrInvalid)
		}
		return grafana{c}, nil
	}
	return nil, fmt.Errorf("%w: unknown source kind %q", ErrInvalid, kind)
}

// apiClient is a source's HTTP side: GET a path of its base URL as JSON, signed in.
type apiClient struct {
	base  *url.URL
	creds Credentials
	hc    *http.Client
}

// maxAnswer bounds an alerting API's answer.
const maxAnswer = 32 << 20

func (c apiClient) get(ctx context.Context, path string, q url.Values, out any) error {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "syre")
	switch {
	case c.creds.APIKey != "":
		req.Header.Set("DD-API-KEY", c.creds.APIKey)
		req.Header.Set("DD-APPLICATION-KEY", c.creds.AppKey)
	case c.creds.Token != "":
		req.Header.Set("Authorization", "Bearer "+c.creds.Token)
	case c.creds.Username != "" || c.creds.Password != "":
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err // a *url.Error names the URL, never a header
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("GET %s: %w", u.Redacted(), err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		msg = textutil.TruncateBytes(msg, 200)
		return fmt.Errorf("GET %s answered %d: %s", u.Redacted(), resp.StatusCode, msg)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s: the answer does not read: %w", u.Redacted(), err)
	}
	return nil
}

// --- Alertmanager -----------------------------------------------------------------------

// alertmanager reads Alertmanager's API v2: the alerts that are active (not silenced,
// not inhibited), each keyed by Alertmanager's own fingerprint.
type alertmanager struct{ c apiClient }

type amAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	Fingerprint  string            `json:"fingerprint"`
	GeneratorURL string            `json:"generatorURL"`
	Status       struct {
		State string `json:"state"`
	} `json:"status"`
}

func (a alertmanager) Firing(ctx context.Context) ([]Alert, error) {
	var got []amAlert
	q := url.Values{"active": {"true"}, "silenced": {"false"}, "inhibited": {"false"}, "unprocessed": {"false"}}
	if err := a.c.get(ctx, "/api/v2/alerts", q, &got); err != nil {
		return nil, err
	}
	out := make([]Alert, 0, len(got))
	for _, x := range got {
		if x.Status.State != "" && x.Status.State != "active" {
			continue
		}
		key := x.Fingerprint
		if key == "" {
			key = hashKey(labelsKey(x.Labels))
		}
		out = append(out, Alert{Key: key, Labels: x.Labels, Name: x.Labels["alertname"],
			Summary: firstOf(x.Annotations, "summary", "description", "message"), URL: x.GeneratorURL, Since: x.StartsAt})
	}
	return out, nil
}

// --- Datadog ------------------------------------------------------------------------------

// datadog reads Datadog's monitors whose groups are in Alert: each alerting group of a
// multi-alert monitor (or the monitor itself) is an alert, labelled with the monitor's
// tags and the group's scope (name:value), the monitor's name as alertname and its id as
// monitor_id.
type datadog struct{ c apiClient }

type ddMonitor struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	Message      string   `json:"message"`
	OverallState string   `json:"overall_state"`
	Tags         []string `json:"tags"`
	State        struct {
		Groups map[string]struct {
			Status          string `json:"status"`
			LastTriggeredTS int64  `json:"last_triggered_ts"`
		} `json:"groups"`
	} `json:"state"`
}

// datadogPageSize is how many monitors a page asks for (Datadog's largest).
const datadogPageSize = 1000

func (d datadog) Firing(ctx context.Context) ([]Alert, error) {
	var out []Alert
	for page := 0; page < 20; page++ {
		var got []ddMonitor
		q := url.Values{"group_states": {"alert"}, "page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(datadogPageSize)}}
		if err := d.c.get(ctx, "/api/v1/monitor", q, &got); err != nil {
			return nil, err
		}
		for _, m := range got {
			out = append(out, d.alerts(m)...)
		}
		if len(got) < datadogPageSize {
			break
		}
	}
	return out, nil
}

// app is the Datadog web app's address of the API's site (api.datadoghq.eu → app.…).
func (d datadog) app() string {
	host := d.c.base.Host
	if h, ok := strings.CutPrefix(host, "api."); ok {
		host = "app." + h
	}
	return d.c.base.Scheme + "://" + host
}

func (d datadog) alerts(m ddMonitor) []Alert {
	base := map[string]string{"alertname": m.Name, "monitor_id": strconv.FormatInt(m.ID, 10)}
	addTags(base, m.Tags)
	url := fmt.Sprintf("%s/monitors/%d", d.app(), m.ID)
	summary := firstLine(m.Message)
	var out []Alert
	for group, g := range m.State.Groups {
		if !strings.EqualFold(g.Status, "alert") {
			continue
		}
		labels := clone(base)
		if group != "*" && group != "" {
			addTags(labels, strings.Split(group, ","))
		}
		a := Alert{Key: fmt.Sprintf("%d/%s", m.ID, group), Labels: labels, Name: m.Name, Summary: summary, URL: url}
		if g.LastTriggeredTS > 0 {
			a.Since = time.Unix(g.LastTriggeredTS, 0).UTC()
		}
		out = append(out, a)
	}
	if len(out) == 0 && strings.EqualFold(m.OverallState, "alert") {
		out = append(out, Alert{Key: strconv.FormatInt(m.ID, 10), Labels: base, Name: m.Name, Summary: summary, URL: url})
	}
	return out
}

// addTags adds Datadog tags as labels: "service:api" → service=api; a tag without a
// value is a label with the value "true".
func addTags(labels map[string]string, tags []string) {
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			v = "true"
		}
		labels[k] = v
	}
}

// --- Grafana --------------------------------------------------------------------------------

// grafana reads Grafana-managed alerts in Prometheus's alerts format: the alerts whose
// state is Alerting (firing), keyed by their labels.
type grafana struct{ c apiClient }

type grafanaAnswer struct {
	Status string `json:"status"`
	Data   struct {
		Alerts []struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
			State       string            `json:"state"`
			ActiveAt    *time.Time        `json:"activeAt"`
		} `json:"alerts"`
	} `json:"data"`
}

func (g grafana) Firing(ctx context.Context) ([]Alert, error) {
	var got grafanaAnswer
	if err := g.c.get(ctx, "/api/prometheus/grafana/api/v1/alerts", nil, &got); err != nil {
		return nil, err
	}
	if got.Status != "" && got.Status != "success" {
		return nil, fmt.Errorf("grafana answered status %q", got.Status)
	}
	var out []Alert
	for _, x := range got.Data.Alerts {
		switch strings.ToLower(x.State) {
		case "alerting", "firing":
		default:
			continue // pending, normal, nodata, error, inactive
		}
		labels := clone(x.Labels)
		delete(labels, "__alert_rule_namespace_uid__")
		a := Alert{Key: hashKey(labelsKey(x.Labels)), Labels: labels, Name: x.Labels["alertname"],
			Summary: firstOf(x.Annotations, "summary", "description")}
		if uid := x.Labels["__alert_rule_uid__"]; uid != "" {
			a.URL = g.c.base.String() + "/alerting/grafana/" + url.PathEscape(uid) + "/view"
		}
		if x.ActiveAt != nil {
			a.Since = x.ActiveAt.UTC()
		}
		out = append(out, a)
	}
	return out, nil
}

// --- helpers ----------------------------------------------------------------------------------

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

func firstOf(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return firstLine(v)
		}
	}
	return ""
}

func firstLine(s string) string {
	return textutil.TruncateBytes(textutil.FirstLine(s), 300)
}

func clone(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
