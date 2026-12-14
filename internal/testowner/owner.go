// Package testowner supplies stable identities for synthetic test workers.
package testowner

import "github.com/relaishq/relais/pkg/sessionstore"

// ID returns the fixture process for a named worker.
func ID(name string) sessionstore.OwnerID {
	return sessionstore.OwnerID{Name: name, Instance: name + "-instance"}
}
