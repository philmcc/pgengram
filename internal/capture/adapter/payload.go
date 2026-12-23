package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// payloadObject is a decoded JSON object whose keys have been normalised with
// normaliseFieldName, so `file_path`, `filePath` and `FilePath` are one key.
// Vendors drift between naming styles, and this keeps every lookup tolerant.
type payloadObject map[string]json.RawMessage

// normaliseFieldName lower-cases a JSON key and drops `_` and `-`.
func normaliseFieldName(fieldName string) string {
	return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(fieldName))
}

// decodePayloadObject decodes rawJSON as a JSON object. Anything else,
// including `null`, is an error.
func decodePayloadObject(rawJSON []byte) (payloadObject, error) {
	var decodedFields map[string]json.RawMessage
	if err := json.Unmarshal(rawJSON, &decodedFields); err != nil {
		return nil, fmt.Errorf("adapter: payload is not a JSON object: %w", err)
	}
	if decodedFields == nil {
		return nil, errors.New("adapter: payload is not a JSON object")
	}
	normalisedFields := make(payloadObject, len(decodedFields))
	for fieldName, fieldValue := range decodedFields {
		normalisedFields[normaliseFieldName(fieldName)] = fieldValue
	}
	return normalisedFields, nil
}

// objectFromRawValue decodes rawValue as an object, or returns nil when it is
// absent or is some other JSON type.
func objectFromRawValue(rawValue json.RawMessage) payloadObject {
	if len(rawValue) == 0 {
		return nil
	}
	decodedObject, err := decodePayloadObject(rawValue)
	if err != nil {
		return nil
	}
	return decodedObject
}

// rawValue returns the first of fieldNames that is present and not JSON null,
// or nil. Names are given in any style; they are normalised before lookup.
func (object payloadObject) rawValue(fieldNames ...string) json.RawMessage {
	for _, fieldName := range fieldNames {
		fieldValue, fieldExists := object[normaliseFieldName(fieldName)]
		if !fieldExists || isJSONNull(fieldValue) {
			continue
		}
		return fieldValue
	}
	return nil
}

// stringValue returns the first of fieldNames holding a non-empty JSON string.
func (object payloadObject) stringValue(fieldNames ...string) string {
	for _, fieldName := range fieldNames {
		fieldValue, fieldExists := object[normaliseFieldName(fieldName)]
		if !fieldExists {
			continue
		}
		if text, isString := stringFromRawValue(fieldValue); isString && text != "" {
			return text
		}
	}
	return ""
}

// isJSONNull reports whether rawValue is empty or the JSON literal null.
func isJSONNull(rawValue json.RawMessage) bool {
	trimmedValue := bytes.TrimSpace(rawValue)
	return len(trimmedValue) == 0 || bytes.Equal(trimmedValue, []byte("null"))
}

// stringFromRawValue decodes rawValue when it is a JSON string.
func stringFromRawValue(rawValue json.RawMessage) (string, bool) {
	trimmedValue := bytes.TrimSpace(rawValue)
	if len(trimmedValue) == 0 || trimmedValue[0] != '"' {
		return "", false
	}
	var text string
	if err := json.Unmarshal(trimmedValue, &text); err != nil {
		return "", false
	}
	return text, true
}

// compactJSON returns rawValue without insignificant whitespace, or "" when it
// is absent or null.
func compactJSON(rawValue json.RawMessage) string {
	if isJSONNull(rawValue) {
		return ""
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, rawValue); err != nil {
		return string(bytes.TrimSpace(rawValue))
	}
	return compacted.String()
}

// textFromRawValue returns a JSON string's content, "" for an absent or null
// value, and compact JSON for anything else.
func textFromRawValue(rawValue json.RawMessage) string {
	if text, isString := stringFromRawValue(rawValue); isString {
		return text
	}
	return compactJSON(rawValue)
}

// errorTextFromRawValue returns the text of an `error` field, treating null,
// false, "" and empty containers as "no error".
func errorTextFromRawValue(rawValue json.RawMessage) string {
	errorText := textFromRawValue(rawValue)
	switch errorText {
	case "false", "{}", "[]":
		return ""
	}
	return errorText
}

// integerFromRawValue decodes rawValue when it is a JSON number.
func integerFromRawValue(rawValue json.RawMessage) *int {
	if isJSONNull(rawValue) {
		return nil
	}
	var number float64
	if err := json.Unmarshal(rawValue, &number); err != nil {
		return nil
	}
	integer := int(number)
	return &integer
}

// commandLineFromRawValue returns a command given as a string, or as an array
// of arguments joined with single spaces.
func commandLineFromRawValue(rawValue json.RawMessage) string {
	if commandText, isString := stringFromRawValue(rawValue); isString {
		return commandText
	}
	var commandArguments []json.RawMessage
	if err := json.Unmarshal(rawValue, &commandArguments); err != nil {
		return ""
	}
	argumentTexts := make([]string, 0, len(commandArguments))
	for _, commandArgument := range commandArguments {
		argumentTexts = append(argumentTexts, textFromRawValue(commandArgument))
	}
	return strings.Join(argumentTexts, " ")
}
