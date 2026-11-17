package pushx

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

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
