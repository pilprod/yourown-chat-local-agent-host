// Package transport defines the local Agent Host's cluster-neutral connector
// boundary.
//
// A connector always initiates its connection from the client to a
// cluster-owned HTTPS endpoint. ClusterProfile and ConnectorConfig deliberately
// contain neither an inbound client endpoint nor provider credentials. Those
// values must not become part of an orchestration-facing task contract.
package transport
