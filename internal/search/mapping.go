package search

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type FieldType string

const (
	Text    FieldType = "text"
	Keyword FieldType = "keyword"
	Number  FieldType = "number"
)

const (
	standardAnalyzer = "standard"
	turkishAnalyzer  = "turkish"
)

type Field struct {
	Type     FieldType `json:"type"`
	Analyzer string    `json:"analyzer,omitempty"`
}

type Mapping map[string]Field

type storedMapping Mapping

func (m *storedMapping) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*m = storedMapping{}
	for name, value := range raw {
		var f Field
		target := any(&f)
		if bytes.HasPrefix(value, []byte(`"`)) {
			target = &f.Type
		}
		if err := json.Unmarshal(value, target); err != nil {
			return err
		}
		(*m)[name] = f
	}
	return nil
}

func (f Field) analyzer() Analyzer {
	if f.Analyzer == turkishAnalyzer {
		return TurkishAnalyzer{}
	}
	return StandardAnalyzer{}
}

func validateMapping(mapping Mapping) error {
	if len(mapping) == 0 {
		return fmt.Errorf("%w: mapping must define at least one field", ErrInvalid)
	}
	for name, f := range mapping {
		if name == "" {
			return fmt.Errorf("%w: field name must not be empty", ErrInvalid)
		}
		switch f.Type {
		case Text, Keyword, Number:
		default:
			return fmt.Errorf("%w: field %q has unknown type %q, expected text, keyword or number", ErrInvalid, name, f.Type)
		}
		switch f.Analyzer {
		case "":
		case standardAnalyzer, turkishAnalyzer:
			if f.Type != Text {
				return fmt.Errorf("%w: field %q is %s, only text fields can have an analyzer", ErrInvalid, name, f.Type)
			}
		default:
			return fmt.Errorf("%w: field %q has unknown analyzer %q, expected standard or turkish", ErrInvalid, name, f.Analyzer)
		}
	}
	return nil
}
