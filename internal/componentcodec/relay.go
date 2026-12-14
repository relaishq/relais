package componentcodec

import (
	"fmt"
	"net/netip"

	"github.com/relaishq/relais/internal/iceufrag"
)

// Relay calls rotate ICE credentials without changing the setup, work or
// history component. Only their transport component uses this wire version.
const RelayTransportVersion = 12

type RelayPath struct {
	LocalUfrag, LocalPwd, RemoteUfrag, RemotePwd string
	Slot, Leg, Public, RestartIdentity           string
}

type relayTransport struct {
	TransportState
	RelayPath
}

func MarshalTransport(state TransportState, path *RelayPath) ([]byte, error) {
	if path == nil {
		return Marshal(Transport, state)
	}
	return marshal([]byte{RelayTransportVersion, Transport}, relayTransport{state, *path})
}

func UnmarshalTransport(data []byte) (TransportState, *RelayPath, error) {
	var state TransportState
	if len(data) < 2 || data[0] != RelayTransportVersion {
		err := Unmarshal(data, Transport, &state)
		return state, nil, err
	}
	var wire relayTransport
	if len(data) > DecodeLimit || data[1] != Transport {
		return state, nil, fmt.Errorf("%w: relay transport header", ErrInvalid)
	}
	err := unmarshal(data, &wire)
	return wire.TransportState, &wire.RelayPath, err
}

// HostVersionOK keeps the legacy transport and relay transport schemas disjoint.
func (p *RelayPath) HostVersionOK(version int) bool {
	if p == nil {
		return version >= 7 && version <= 9
	}
	return version == 11 || version == 12
}

// Validate binds a mutable relay generation to its immutable setup.
func (path *RelayPath) Validate(setup ConnectionSetup) error {
	if path == nil {
		return nil
	}
	id, _, ok := iceufrag.Parse(path.LocalUfrag)
	leg, errLeg := netip.ParseAddrPort(path.Leg)
	public, errPublic := netip.ParseAddrPort(path.Public)
	if !ok || id != setup.ID || setup.LocalUfrag != id || setup.LocalPwd != "" || setup.RemoteUfrag != "" || setup.RemotePwd != "" ||
		path.LocalPwd == "" || path.RemoteUfrag == "" || path.RemotePwd == "" || path.Slot == "" || path.RestartIdentity == "" ||
		errLeg != nil || leg.Port() == 0 || leg.String() != path.Leg || errPublic != nil || public.Port() == 0 || public.String() != path.Public {
		return fmt.Errorf("%w: relay transport", ErrInvalid)
	}
	return nil
}
