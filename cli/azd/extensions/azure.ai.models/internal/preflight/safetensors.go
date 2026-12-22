// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// cspell:ignore dtype FNUZ

package preflight

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"unicode/utf8"
)

func readSafeTensorsHeader(file io.Reader, fileSize, remaining int64) ([]byte, error) {
	var prefix [8]byte
	if fileSize < int64(len(prefix)) {
		return nil, errors.New("SafeTensors length prefix is incomplete")
	}
	if _, err := io.ReadFull(file, prefix[:]); err != nil {
		return nil, err
	}
	length := binary.LittleEndian.Uint64(prefix[:])
	if length == 0 || length > uint64(fileSize-int64(len(prefix))) {
		return nil, errors.New("SafeTensors header length is invalid for this file")
	}
	if remaining < int64(len(prefix)) || length > uint64(remaining-int64(len(prefix))) {
		return nil, errors.New("SafeTensors header exceeds the 64 MiB Assess request limit")
	}
	maxInt := uint64(^uint(0) >> 1)
	if length > maxInt-uint64(len(prefix)) {
		return nil, errors.New("SafeTensors header exceeds the supported allocation size")
	}
	headerLength := int(length) //nolint:gosec // length is bounded by the platform maxInt above
	data := make([]byte, len(prefix)+headerLength)
	copy(data, prefix[:])
	header := data[len(prefix):]
	if _, err := io.ReadFull(file, header); err != nil {
		return nil, err
	}
	if err := validateSafeTensorsHeader(header, fileSize-int64(len(data))); err != nil {
		return nil, err
	}
	return data, nil
}

func validateSafeTensorsHeader(header []byte, tensorBytes int64) error {
	invalid := errors.New("malformed SafeTensors header or invalid tensor offsets")
	if len(header) == 0 || header[0] != '{' {
		return invalid
	}
	type interval struct{ start, end int64 }
	var ranges []interval
	err := jsonObject(header, func(key string, raw json.RawMessage) error {
		if key == "__metadata__" {
			return jsonObject(raw, func(_ string, value json.RawMessage) error {
				if len(value) == 0 || value[0] != '"' {
					return invalid
				}
				return nil
			})
		}
		if len(ranges) == 250_000 {
			return errors.New("SafeTensors header exceeds the supported tensor count")
		}
		var dtype string
		var shape, offsets []*int64
		if err := jsonObject(raw, func(key string, value json.RawMessage) error {
			switch key {
			case "dtype":
				return json.Unmarshal(value, &dtype)
			case "shape":
				return json.Unmarshal(value, &shape)
			case "data_offsets":
				return json.Unmarshal(value, &offsets)
			default:
				return invalid
			}
		}); err != nil {
			return invalid
		}
		if dtype == "" || shape == nil || len(offsets) != 2 || offsets[0] == nil || offsets[1] == nil {
			return invalid
		}
		start, end := *offsets[0], *offsets[1]
		if start < 0 || end < start || end > tensorBytes {
			return invalid
		}
		bits := safeTensorsDtypeBits(dtype)
		if bits == 0 {
			return errors.New("SafeTensors header contains an unsupported tensor dtype")
		}
		empty := false
		for _, dim := range shape {
			if dim == nil || *dim < 0 {
				return invalid
			}
			empty = empty || *dim == 0
		}
		if empty {
			bits = 0
		} else {
			for _, dim := range shape {
				if bits > math.MaxInt64 / *dim {
					return invalid
				}
				bits *= *dim
			}
		}
		if bits%8 != 0 || bits/8 != end-start {
			return invalid
		}
		ranges = append(ranges, interval{start, end})
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(ranges, func(a, b interval) int {
		if order := cmp.Compare(a.start, b.start); order != 0 {
			return order
		}
		return cmp.Compare(a.end, b.end)
	})
	cursor := int64(0)
	for _, r := range ranges {
		if r.start != cursor {
			return invalid
		}
		cursor = r.end
	}
	if cursor != tensorBytes {
		return invalid
	}
	return nil
}

// Keep supported widths in sync with the service's FoundryBaseModelComparison.
func safeTensorsDtypeBits(dtype string) int64 {
	switch dtype {
	case "F4":
		return 4
	case "F6_E2M3", "F6_E3M2":
		return 6
	case "BOOL", "U8", "I8", "F8_E4M3", "F8_E5M2", "F8_E8M0", "F8_E4M3FNUZ", "F8_E5M2FNUZ":
		return 8
	case "I16", "U16", "F16", "BF16":
		return 16
	case "I32", "U32", "F32":
		return 32
	case "I64", "U64", "F64", "C64":
		return 64
	default:
		return 0
	}
}

// jsonObject rejects duplicate properties and trailing data before bytes can be sent as a header.
func jsonObject(data []byte, visit func(string, json.RawMessage) error) error {
	invalid := errors.New("invalid JSON object")
	if !utf8.Valid(data) {
		return invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return invalid
	}
	keys := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || keys[key] {
			return invalid
		}
		keys[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return invalid
		}
		if err := visit(key, value); err != nil {
			return err
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return invalid
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return invalid
	}
	return nil
}
