//go:build !linux

package packettrace

import "errors"

func Start(*Journal, CaptureConfig) (*Collector, error) {
	return nil, errors.New("packet capture requires Linux")
}
