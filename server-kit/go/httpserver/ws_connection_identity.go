package httpserver

import (
	"crypto/rand"
	"net/url"
	"strings"
)

// newWSConnectionIdentity returns the registry key and the client labels of a new connection.
//
// The key is random, so a client cannot choose it or predict it.
// The labels come from the query string. Two connections can have the same labels,
// for example when a reconnect arrives before the old socket ends.
func newWSConnectionIdentity(query url.Values) (connectionID, clientID, deviceID string) {
	connectionID = "conn_" + rand.Text()
	clientID = strings.TrimSpace(query.Get("connection_id"))
	deviceID = strings.TrimSpace(query.Get("deviceId"))
	if deviceID == "" {
		deviceID = clientID
	}
	if deviceID == "" {
		deviceID = connectionID
	}
	return connectionID, clientID, deviceID
}

// acceptsTarget reports whether an event for a user and a device goes to this connection.
// An empty user or device is not a filter.
//
// WARNING: a client chooses its labels, so a label only narrows a user target.
// Without a user, a device target matches only the generated connection ID.
func (c *wsConnection) acceptsTarget(user, device string) bool {
	if user != "" {
		c.mu.RLock()
		signedInAs := c.userID
		c.mu.RUnlock()
		if user != signedInAs {
			return false
		}
	}
	if device == "" || device == c.id {
		return true
	}
	return user != "" && (device == c.deviceID || device == c.clientID)
}
