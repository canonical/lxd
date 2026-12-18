//go:build linux && cgo

package idmap

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseRawIdmap parses an IDMAP string.
func ParseRawIdmap(value string) ([]IdmapEntry, error) {
	getRange := func(r string) (int64, int64, error) {
		baseStr, endStr, hasRange := strings.Cut(r, "-")

		// The kernel uses 32-bit IDs, larger values would get truncated when the map is applied.
		base, err := strconv.ParseUint(baseStr, 10, 32)
		if err != nil {
			return -1, -1, err
		}

		end := base
		if hasRange {
			if strings.Contains(endStr, "-") {
				return -1, -1, fmt.Errorf("Invalid ID map range %q", r)
			}

			end, err = strconv.ParseUint(endStr, 10, 32)
			if err != nil {
				return -1, -1, err
			}

			if end < base {
				return -1, -1, fmt.Errorf("Invalid ID map range %q", r)
			}
		}

		return int64(base), int64(end-base) + 1, nil
	}

	ret := IdmapSet{}

	for line := range strings.SplitSeq(value, "\n") {
		if line == "" {
			continue
		}

		entries := strings.Split(line, " ")
		if len(entries) != 3 {
			return nil, fmt.Errorf("Invalid ID map line %q", line)
		}

		outsideBase, outsideSize, err := getRange(entries[1])
		if err != nil {
			return nil, err
		}

		insideBase, insideSize, err := getRange(entries[2])
		if err != nil {
			return nil, err
		}

		if insideSize != outsideSize {
			return nil, fmt.Errorf("The ID map ranges are of different sizes %q", line)
		}

		entry := IdmapEntry{
			Hostid:   outsideBase,
			Nsid:     insideBase,
			Maprange: insideSize,
		}

		switch entries[0] {
		case "both":
			entry.Isuid = true
			entry.Isgid = true
			err := ret.AddSafe(entry)
			if err != nil {
				return nil, err
			}

		case "uid":
			entry.Isuid = true
			err := ret.AddSafe(entry)
			if err != nil {
				return nil, err
			}

		case "gid":
			entry.Isgid = true
			err := ret.AddSafe(entry)
			if err != nil {
				return nil, err
			}

		default:
			return nil, fmt.Errorf("Invalid ID map type %q", line)
		}
	}

	return ret.Idmap, nil
}
