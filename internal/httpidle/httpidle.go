// Package httpidle holds the idle timeouts of private HTTP connections.
//
// A client must drop an idle connection before its server does. Otherwise a
// request can cross the server's close on the wire. Go does not repeat a POST
// or DELETE that may have been processed, so the caller gets EOF and an
// uncertain result, although no handler ran.
package httpidle

import "time"

// ClientTimeout is the longest time a private HTTP client keeps an idle
// connection. It equals the timeout of http.DefaultTransport, which every
// http.Client without its own transport uses.
const ClientTimeout = 90 * time.Second

// ServerTimeout is the time after which a private HTTP server closes an idle
// connection. The factor of two covers network delay and a paused process.
const ServerTimeout = 2 * ClientTimeout
