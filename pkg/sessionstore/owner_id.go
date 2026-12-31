package sessionstore

import (
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// DialOutInstancePrefix tags the process nonce at startup so a tokenless
// registration can never authorize an owner authenticated on a command link.
const DialOutInstancePrefix = "dial-out:"

func (o OwnerID) DialOut() bool { return strings.HasPrefix(o.Instance, DialOutInstancePrefix) }

// OwnerID identifies one worker process across command-link reconnects and
// relay registrations. An endpoint is learned separately by each relay.
type OwnerID struct {
	Name     string `json:"name"`
	Instance string `json:"instance"`
}

func (o OwnerID) IsValid() bool { return o.Name != "" && o.Instance != "" }

// String is the Redis lease field and worker index suffix. Neither component
// can introduce the separator or a Redis Cluster hash tag.
func (o OwnerID) String() string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(o.Name)) + "." + enc.EncodeToString([]byte(o.Instance))
}

// ComponentOwner is the owner in the metadata of a split checkpoint, which holds
// 64 bytes. A longer ID, such as that of a function worker, goes in as a digest
// that the commit script can also make. It has no separator, so it equals no ID.
func (o OwnerID) ComponentOwner() string {
	id := o.String()
	if len(id) <= 64 {
		return id
	}
	return fmt.Sprintf("%x", sha1.Sum([]byte(id)))
}

func parseOwnerID(s string) (OwnerID, error) {
	left, right, ok := strings.Cut(s, ".")
	enc := base64.RawURLEncoding.Strict()
	name, errName := enc.DecodeString(left)
	instance, errInstance := enc.DecodeString(right)
	owner := OwnerID{Name: string(name), Instance: string(instance)}
	if !ok || errName != nil || errInstance != nil || !owner.IsValid() || owner.String() != s {
		return OwnerID{}, errors.New("sessionstore: invalid owner ID")
	}
	return owner, nil
}
