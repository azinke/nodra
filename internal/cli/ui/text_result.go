package ui

import (
	"encoding/json"
	"io"
)

// TextResult gives a command a text view and a separate structured representation.
type TextResult struct {
	Data  any
	Write func(io.Writer) error
}

func (result TextResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(result.Data)
}
