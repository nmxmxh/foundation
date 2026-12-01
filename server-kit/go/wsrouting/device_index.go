package wsrouting

import "slices"

// deviceRoute holds the local connections of one device.
//
// A client chooses its device ID, so a second connection can present an ID that is in use.
// The first user that signs in holds the device until its last connection ends.
// current is the newest connection of that user. If no user holds the device, it is the newest guest.
// A guest or another user therefore cannot take the route, remove it, or receive its targets.
// WARNING: a device ID is not a credential. Send private data to a user target.
type deviceRoute struct {
	current string
	// others holds the rest. It stays nil for a device with one connection, the usual case.
	others []string
}

func (r *Router) addDeviceRouteLocked(info *ConnectionInfo) {
	route := r.byDevice[info.DeviceID]
	holder := r.userLocked(route.current)
	switch {
	case route.current == "":
		route.current = info.ConnectionID
	case holder == "" || holder == info.UserID:
		route.others = append(route.others, route.current)
		route.current = info.ConnectionID
	default:
		route.others = append(route.others, info.ConnectionID)
	}
	r.byDevice[info.DeviceID] = route
}

func (r *Router) removeDeviceRouteLocked(info *ConnectionInfo) {
	route := r.byDevice[info.DeviceID]
	if route.current != info.ConnectionID {
		if index := slices.Index(route.others, info.ConnectionID); index >= 0 {
			route.others = slices.Delete(route.others, index, index+1)
			r.byDevice[info.DeviceID] = route
		}
		return
	}
	if len(route.others) == 0 {
		delete(r.byDevice, info.DeviceID)
		return
	}
	next := r.nextDeviceConnectionLocked(route.others, info.UserID)
	route.current = route.others[next]
	route.others = slices.Delete(route.others, next, next+1)
	r.byDevice[info.DeviceID] = route
}

// nextDeviceConnectionLocked returns the index of the connection that replaces current.
// The holder keeps the device. If the holder is gone, the first other signed-in user gets it.
func (r *Router) nextDeviceConnectionLocked(others []string, holder string) int {
	if holder != "" {
		if index := r.newestOfUserLocked(others, holder); index >= 0 {
			return index
		}
	}
	for _, connectionID := range others {
		if user := r.userLocked(connectionID); user != "" {
			return r.newestOfUserLocked(others, user)
		}
	}
	return len(others) - 1
}

func (r *Router) newestOfUserLocked(connectionIDs []string, user string) int {
	for i, connectionID := range slices.Backward(connectionIDs) {
		if r.userLocked(connectionID) == user {
			return i
		}
	}
	return -1
}

// forEachDeviceTargetLocked visits the connections of the user that holds the device.
// If no user holds it, it visits each guest of the device.
func (r *Router) forEachDeviceTargetLocked(deviceID string, fn func(connectionID string) bool) {
	route := r.byDevice[deviceID]
	if route.current == "" || !fn(route.current) || len(route.others) == 0 {
		return
	}
	holder := r.userLocked(route.current)
	for _, connectionID := range route.others {
		if r.userLocked(connectionID) == holder && !fn(connectionID) {
			return
		}
	}
}

// userLocked returns the signed-in user of a connection, or empty for a guest.
func (r *Router) userLocked(connectionID string) string {
	if info := r.connections[connectionID]; info != nil {
		return info.UserID
	}
	return ""
}
