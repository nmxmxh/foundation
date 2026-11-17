package pushx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFCMConfigValidation(t *testing.T) {
	c := FCMConfig{}
	if c.Valid() {
		t.Fatal("empty config should be invalid")
	}

	c.ProjectID = "proj-123"
	if c.Valid() {
		t.Fatal("config without token provider should be invalid")
	}

	c.TokenProvider = func(context.Context) (string, error) { return "token", nil }
	if !c.Valid() {
		t.Fatal("valid config rejected")
	}

	sender, err := NewFCMSender(c)
	if err != nil || sender == nil {
		t.Fatalf("failed to create FCM sender: %v", err)
	}

	_, err = NewFCMSender(FCMConfig{})
	if err == nil {
		t.Fatal("expected error with invalid config")
	}
}

func TestFCMSend(t *testing.T) {
	for _, tc := range []struct {
		status  int
		outcome Outcome
	}{
		{http.StatusOK, Accepted},
		{http.StatusNotFound, Expired},
		{http.StatusGone, Expired},
		{http.StatusTooManyRequests, Retry},
		{http.StatusInternalServerError, Retry},
		{http.StatusBadRequest, Rejected},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			cfg := FCMConfig{
				ProjectID: "test-proj",
				TokenProvider: func(context.Context) (string, error) {
					return "mock-bearer-token", nil
				},
			}
			sender, err := NewFCMSender(cfg)
			if err != nil {
				t.Fatalf("failed to create sender: %v", err)
			}

			sender.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer mock-bearer-token" {
					t.Fatalf("unexpected authorization header: %s", r.Header.Get("Authorization"))
				}
				if r.Header.Get("Content-Type") != "application/json" {
					t.Fatalf("unexpected content type: %s", r.Header.Get("Content-Type"))
				}
				return &http.Response{
					StatusCode: tc.status,
					Body:       io.NopCloser(strings.NewReader(`{"name":"projects/test-proj/messages/123"}`)),
					Header:     http.Header{"Retry-After": []string{"60"}},
				}, nil
			})

			d := item()
			d.Destination = Destination{Endpoint: "device-fcm-token"}
			d.Payload = []byte(`{"title":"hello"}`)

			res := sender.Send(context.Background(), d)
			if res.Outcome != tc.outcome {
				t.Fatalf("expected outcome %s, got %s", tc.outcome, res.Outcome)
			}
			if tc.status == http.StatusTooManyRequests && res.RetryAfter != 60*time.Second {
				t.Fatalf("expected 60s retry after, got %v", res.RetryAfter)
			}
		})
	}

	// Test token provider failure.
	cfg := FCMConfig{
		ProjectID: "test-proj",
		TokenProvider: func(context.Context) (string, error) {
			return "", errors.New("token failed")
		},
	}
	sender, _ := NewFCMSender(cfg)
	d := item()
	d.Destination = Destination{Endpoint: "device-fcm-token"}
	res := sender.Send(context.Background(), d)
	if res.Outcome != Retry {
		t.Fatalf("expected Retry on token provider failure, got %s", res.Outcome)
	}

	// Test invalid payload.
	d.Payload = nil
	if sender.Send(context.Background(), d).Outcome != Rejected {
		t.Fatal("expected Rejected for empty payload")
	}
}

// TestFCMSendWrapsPlainTextAndRetriesTransportErrors covers the non-JSON wrap
// path, the correlation header, and transport failure classification.
func TestFCMSendWrapsPlainTextAndRetriesTransportErrors(t *testing.T) {
	sender, err := NewFCMSender(FCMConfig{
		ProjectID:     "test-proj",
		TokenProvider: func(context.Context) (string, error) { return "tok", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	var body string
	sender.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		if r.Header.Get("X-Correlation-ID") != "corr-1" {
			t.Fatalf("correlation header = %q", r.Header.Get("X-Correlation-ID"))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
	})
	d := item()
	d.Destination = Destination{Endpoint: "device"}
	d.CorrelationID = "corr-1"
	d.Payload = []byte(`plain "text" message`)
	if res := sender.Send(context.Background(), d); res.Outcome != Accepted {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	if !strings.Contains(body, `"data":{"body":"plain \"text\" message"}`) {
		t.Fatalf("plain text not wrapped as a JSON body field: %s", body)
	}

	sender.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset")
	})
	if res := sender.Send(context.Background(), d); res.Outcome != Retry {
		t.Fatalf("transport error outcome = %s, want Retry", res.Outcome)
	}

	d.Payload = make([]byte, 3001)
	if res := sender.Send(context.Background(), d); res.Outcome != Rejected {
		t.Fatalf("oversize payload outcome = %s, want Rejected", res.Outcome)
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
