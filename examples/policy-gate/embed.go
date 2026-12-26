// Package policygate carries the example graphula/v1 graphs that ship inside the tided binary.
package policygate

import _ "embed"

// FetchEscalationGraph is fetch-escalation.graphula.json, the graph `tided fetch -auto` evaluates
// when an operator-installed graphula binary is present. internal/policy holds the Go table that
// mirrors it case for case for machines without the binary.
//
//go:embed fetch-escalation.graphula.json
var FetchEscalationGraph []byte
