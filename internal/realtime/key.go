package realtime

import (
	"fmt"
	"log/slog"
	"net/http"
)

const redacted = "[redacted]"

// Key is a vendor key. It is read once at worker startup and leaves this value
// only as the Authorization header of a request to the adapter's pinned origin.
// Every printing, logging and encoding path shows "[redacted]". The secret
// sits behind a pointer: when fmt formats a struct that holds a Key in an
// unexported field it cannot call Key's methods, and a nested pointer prints
// only as an address.
type Key struct{ secret *keySecret }

type keySecret struct{ value string }

func NewKey(secret string) Key {
	if secret == "" {
		return Key{}
	}
	return Key{secret: &keySecret{value: secret}}
}

func (k Key) Empty() bool { return k.secret == nil }

// SetAuthorization writes the bearer header. Adapters call it only for a
// request to their pinned origin.
func (k Key) SetAuthorization(h http.Header) {
	h.Set("Authorization", "Bearer "+k.secret.value)
}

func (Key) String() string               { return redacted }
func (Key) GoString() string             { return redacted }
func (Key) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(redacted)) }
func (Key) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Key) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (Key) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
