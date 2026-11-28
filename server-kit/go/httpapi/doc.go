// Package httpapi converts HTTP requests into dispatch envelopes. It hides how
// a route becomes a dispatch plan. It hides how path, query, and header values
// enter the payload.
//
// It also hides how request metadata and correlation IDs are derived. Upload
// routes are in package transferroute.
package httpapi
