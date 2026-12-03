package gen

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// ParseJSONObject decodes data as one JSON object, numbers kept verbatim
// (json.Number): anything else, or trailing data, is an error.
func ParseJSONObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errors.New("not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON object")
	}
	return root, nil
}

// EncodeJSON returns v as the JSON files atelier edits are written:
// indented by two spaces, HTML characters unescaped, ending in a newline.
func EncodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
