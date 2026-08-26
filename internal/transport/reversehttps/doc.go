// Package reversehttps implements the outbound, long-polling HTTPS transport
// used by one local Agent Host runtime slot.
//
// The connector deliberately transports HTTP envelopes without interpreting
// A2A payloads. It never accepts an inbound listener and it never handles
// provider credentials. Its only credential is the connector Bearer token
// supplied by TokenSource.
package reversehttps
