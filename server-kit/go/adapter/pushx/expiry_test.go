package pushx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTTLFollowsTheDeadline(t *testing.T) {
	now := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		deadline time.Time
		want     time.Duration
	}{
		{time.Time{}, DefaultTTL},
		{now.Add(19200 * time.Millisecond), 20 * time.Second},
		{now.Add(20 * time.Second), 20 * time.Second},
		{now.Add(-time.Second), 0},
		{now.Add(60 * 24 * time.Hour), MaxTTL},
	} {
		if got := (Delivery{Deadline: tc.deadline}).TTL(now); got != tc.want {
			t.Errorf("TTL for %v = %v, want %v", tc.deadline.Sub(now), got, tc.want)
		}
	}
}

func TestRunnerHonoursDeadlineUrgencyAndTopic(t *testing.T) {
	sent := 0
	result := Result{Outcome: Accepted}
	r, _ := New(&storeStub{}, senderFunc(func(context.Context, Delivery) Result { sent++; return result }), DefaultOptions())
	late := item()
	late.Deadline = time.Now().Add(-time.Millisecond)
	if got := r.deliver(context.Background(), late); got.Outcome != Lapsed || sent != 0 {
		t.Fatalf("a message past its deadline = %v (sent %d); it must lapse unsent", got, sent)
	}
	for _, mutate := range []func(*Delivery){
		func(d *Delivery) { d.Urgency = "urgent" },
		func(d *Delivery) { d.Topic = strings.Repeat("a", 33) },
		func(d *Delivery) { d.Topic = "has space" },
		func(d *Delivery) { d.Deadline = time.Now().Add(MaxTTL + time.Hour) },
	} {
		d := item()
		mutate(&d)
		if r.deliver(context.Background(), d).Outcome != Rejected {
			t.Fatalf("accepted %+v", d)
		}
	}
	// A retry that would wake after the deadline is lapsed now, not later.
	result = Result{Outcome: Retry, RetryAfter: 30 * time.Second, StatusCode: 503}
	soon := item()
	soon.Deadline = time.Now().Add(10 * time.Second)
	if got := r.deliver(context.Background(), soon); got.Outcome != Lapsed || got.StatusCode != 503 {
		t.Fatalf("retry past deadline = %+v", got)
	}
	soon.Deadline = time.Now().Add(time.Hour)
	if got := r.deliver(context.Background(), soon); got.Outcome != Retry {
		t.Fatalf("retry inside deadline = %+v", got)
	}
	result = Result{Outcome: Lapsed}
	if got := r.deliver(context.Background(), item()); got.Outcome != Lapsed {
		t.Fatalf("a sender's lapse was rewritten to %v", got)
	}
}

func TestWebPushCarriesTTLUrgencyAndTopic(t *testing.T) {
	w, err := NewWebPush(keys(t))
	if err != nil {
		t.Fatal(err)
	}
	var headers http.Header
	w.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers = r.Header.Clone()
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	d := item()
	d.Destination = destination(t)
	if got := w.Send(context.Background(), d); got.Outcome != Accepted || headers.Get("TTL") != "3600" || headers.Get("Urgency") != "normal" || headers.Get("Topic") != "" {
		t.Fatalf("defaults: %v TTL=%q Urgency=%q", got.Outcome, headers.Get("TTL"), headers.Get("Urgency"))
	}
	d.Deadline, d.Urgency, d.Topic = time.Now().Add(20*time.Second), UrgencyHigh, "offer-123"
	w.Send(context.Background(), d)
	if ttl, _ := strconv.Atoi(headers.Get("TTL")); ttl < 19 || ttl > 20 || headers.Get("Urgency") != "high" || headers.Get("Topic") != "offer-123" {
		t.Fatalf("ride offer headers TTL=%q Urgency=%q Topic=%q", headers.Get("TTL"), headers.Get("Urgency"), headers.Get("Topic"))
	}
}

func TestFCMAndAPNsCarryTTLUrgencyAndTopic(t *testing.T) {
	fcm, err := NewFCMSender(FCMConfig{ProjectID: "p", TokenProvider: func(context.Context) (string, error) { return "t", nil }})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Message struct {
			Android struct {
				TTL         string `json:"ttl"`
				Priority    string `json:"priority"`
				CollapseKey string `json:"collapse_key"`
			} `json:"android"`
			APNs    struct{ Headers map[string]string } `json:"apns"`
			WebPush struct{ Headers map[string]string } `json:"webpush"`
		} `json:"message"`
	}
	fcm.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	d := item()
	d.Destination.Endpoint = "device-token"
	d.Payload = []byte(`{"title":"New ride request"}`)
	d.Deadline, d.Urgency, d.Topic = time.Now().Add(20*time.Second), UrgencyHigh, "offer-123"
	fcm.Send(context.Background(), d)
	m := body.Message
	if m.Android.Priority != "HIGH" || (m.Android.TTL != "20s" && m.Android.TTL != "19s") || m.Android.CollapseKey != "offer-123" {
		t.Errorf("android = %+v", m.Android)
	}
	if m.APNs.Headers["apns-priority"] != "10" || m.APNs.Headers["apns-collapse-id"] != "offer-123" || m.APNs.Headers["apns-expiration"] == "" {
		t.Errorf("apns = %+v", m.APNs.Headers)
	}
	if m.WebPush.Headers["Urgency"] != "high" || m.WebPush.Headers["Topic"] != "offer-123" {
		t.Errorf("webpush = %+v", m.WebPush.Headers)
	}

	apns, err := NewAPNsSender(APNsConfig{KeyID: "K", TeamID: "T", BundleID: "com.example", PrivateKey: testAPNsKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	var headers http.Header
	apns.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers = r.Header.Clone()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})
	d.Urgency = UrgencyLow
	apns.Send(context.Background(), d)
	expires, _ := strconv.ParseInt(headers.Get("apns-expiration"), 10, 64)
	if headers.Get("apns-priority") != "5" || headers.Get("apns-collapse-id") != "offer-123" || expires < time.Now().Unix()+18 || expires > time.Now().Unix()+21 {
		t.Errorf("apns headers = %v", headers)
	}
}

func TestNotificationPayload(t *testing.T) {
	expires := time.Date(2026, 11, 2, 9, 0, 20, 0, time.UTC)
	n := Notification{
		ID: "offer-1", Recipient: "user_9", Theme: "map", Title: "New ride request · ₦5,085",
		Body: strings.Repeat("Pickup at Ikeja City Mall. ", 20), URL: "/home?offer=1",
		Image: "/v1/notification-maps/offer/1.png?exp=1&sig=x", Tag: "offer-1",
		Actions: []Action{{"view", "View request", "/home"}}, Data: map[string]string{"fare": "₦5,085"},
		ExpiresAt: expires,
	}
	payload, err := n.Payload()
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	_ = json.Unmarshal(payload, &wire)
	if wire["v"].(float64) != 1 || wire["theme"] != "map" || wire["expires_at"] != "2026-11-02T09:00:20Z" || wire["recipient"] != "user_9" {
		t.Errorf("wire = %v", wire)
	}
	if body := wire["body"].(string); len([]rune(body)) > maxBodyRunes || !strings.HasSuffix(body, "…") {
		t.Errorf("body was not clipped at a word: %q", body)
	}
	for name, mutate := range map[string]func(*Notification){
		"no recipient":      func(n *Notification) { n.Recipient = "" },
		"no title":          func(n *Notification) { n.Title = " " },
		"absolute url":      func(n *Notification) { n.URL = "https://evil.test/" },
		"protocol relative": func(n *Notification) { n.URL = "//evil.test/" },
		"http image":        func(n *Notification) { n.Image = "http://maps.test/a.png" },
		"theme case":        func(n *Notification) { n.Theme = "Map" },
		"three actions":     func(n *Notification) { n.Actions = make([]Action, 3) },
		"action off origin": func(n *Notification) { n.Actions = []Action{{"go", "Go", "https://evil.test"}} },
		"long data":         func(n *Notification) { n.Data = map[string]string{"k": strings.Repeat("x", 65)} },
		"bad data key":      func(n *Notification) { n.Data = map[string]string{"Key": "v"} },
		"spaced id":         func(n *Notification) { n.ID = "a b" },
		"oversized whole": func(n *Notification) {
			n.Data, n.Title, n.Body = bigData(), strings.Repeat("€", 80), strings.Repeat("€", 240)
			n.Image = "https://cdn.example.com/" + strings.Repeat("a", 480)
		},
		"https image allowed": nil,
	} {
		c := n
		if mutate == nil {
			c.Image = "https://cdn.example.com/card.png"
			if _, err := c.Payload(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		mutate(&c)
		if _, err := c.Payload(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func bigData() map[string]string {
	data := map[string]string{}
	for i := range 8 {
		data["field_"+strconv.Itoa(i)] = strings.Repeat("€", 64)
	}
	return data
}

func TestVAPIDKeysAndSignedPaths(t *testing.T) {
	public, private, err := GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	if !(WebPushConfig{public, private, "mailto:ops@example.com"}).Valid() || len(public) != 87 || len(private) != 43 {
		t.Fatalf("generated pair is not a valid config: %d/%d", len(public), len(private))
	}
	t.Setenv("WEB_PUSH_PUBLIC_KEY", " "+public)
	t.Setenv("WEB_PUSH_PRIVATE_KEY", private)
	t.Setenv("WEB_PUSH_SUBJECT", "mailto:ops@example.com")
	if c := WebPushConfigFromEnv(); !c.Valid() || !c.Enabled() || (WebPushConfig{}).Enabled() {
		t.Fatal("env config not read")
	}

	secret := []byte("0123456789abcdef0123")
	now := time.Unix(1_800_000_000, 0)
	signed := SignPath(secret, "/v1/notification-maps/offer/1.png", now.Add(time.Hour))
	path, query, _ := strings.Cut(signed, "?")
	if err := VerifyPath(secret, path, query, now); err != nil {
		t.Fatalf("own signature rejected: %v", err)
	}
	for name, check := range map[string]func() error{
		"expired":      func() error { return VerifyPath(secret, path, query, now.Add(2*time.Hour)) },
		"other path":   func() error { return VerifyPath(secret, "/v1/notification-maps/offer/2.png", query, now) },
		"later expiry": func() error { return VerifyPath(secret, path, strings.Replace(query, "exp=", "exp=9", 1), now) },
		"other secret": func() error { return VerifyPath([]byte("another-secret-0000"), path, query, now) },
		"short secret": func() error { return VerifyPath([]byte("short"), path, query, now) },
		"no query":     func() error { return VerifyPath(secret, path, "", now) },
	} {
		if check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
