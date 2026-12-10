package packettrace

import (
	"encoding/json"
	"io"
	"strings"
)

// Each host can fill one journal. Decode streams individually so a merged
// archive can exceed one journal without buffering its entire JSON encoding.
// The remaining fields and each individual stream still fit one byte budget.
func decodeArchive(r io.Reader, budget int64) (*Archive, error) {
	l := &io.LimitedReader{R: r, N: budget + 1}
	d := json.NewDecoder(l)
	d.DisallowUnknownFields()
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errSchema
	}
	var a Archive
	var refunded int64
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, ok := key.(string)
		name = strings.ToLower(name)
		if !ok || seen[name] {
			return nil, errSchema
		}
		seen[name] = true
		switch name {
		case "version":
			err = d.Decode(&a.Version)
		case "expected":
			err = d.Decode(&a.Expected)
		case "calls":
			err = d.Decode(&a.Calls)
		case "streams":
			refunded, err = decodeStreams(d, l, &a, budget)
		default:
			return nil, errSchema
		}
		if err != nil {
			return nil, err
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return nil, errSchema
	}
	if _, err = d.Token(); err != io.EOF || l.N <= 0 {
		return nil, errSchema
	}
	limit := budget
	if a.Version == 2 {
		limit *= int64(max(1, len(a.Streams)))
	}
	if budget+1+refunded-l.N > limit {
		return nil, errSchema
	}
	return &a, a.Validate()
}

func decodeStreams(d *json.Decoder, l *io.LimitedReader, a *Archive, budget int64) (int64, error) {
	start, err := d.Token()
	if err != nil || start == nil {
		return 0, err
	} // JSON null is an empty inventory
	if start != json.Delim('[') {
		return 0, errSchema
	}
	var refunded int64
	var sources uint32
	for d.More() {
		if len(a.Streams) == 31 {
			return 0, errSchema
		}
		pos := d.InputOffset()
		var s Stream
		if err := d.Decode(&s); err != nil {
			return 0, err
		}
		size := d.InputOffset() - pos
		if size > budget || s.Source < Application || s.Source >= 32 || sources&(1<<s.Source) != 0 {
			return 0, errSchema
		}
		sources |= 1 << s.Source
		a.Streams = append(a.Streams, &s)
		if a.Version != 1 {
			// Refund only the bytes consumed by this stream. Decoder read-ahead
			// and bytes outside the array continue to count against the limit.
			l.N += size
			refunded += size
		}
	}
	end, err := d.Token()
	if err != nil || end != json.Delim(']') {
		return 0, errSchema
	}
	return refunded, nil
}
