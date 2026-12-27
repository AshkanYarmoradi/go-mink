package postgres

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"go-mink.dev/adapters"
)

// auditEnvelope is stored in a one-element JSON array, a shape that cannot
// collide with the ordinary map[string]string metadata. JSON encodes []byte
// as base64, preserving arbitrary bytes even in metadata keys.
type auditEnvelope struct {
	Fields   map[string][]byte `json:"fields,omitempty"`
	Metadata [][2][]byte       `json:"metadata,omitempty"`
}

func auditTextFields(e *adapters.AuditEntry) map[string]*string {
	return map[string]*string{
		"command_type":   &e.CommandType,
		"command_id":     &e.CommandID,
		"aggregate_id":   &e.AggregateID,
		"actor":          &e.Actor,
		"tenant_id":      &e.TenantID,
		"correlation_id": &e.CorrelationID,
		"causation_id":   &e.CausationID,
		"error":          &e.Error,
	}
}

func auditTextSupported(s string) bool {
	return !strings.ContainsRune(s, 0) && utf8.ValidString(s)
}

func auditColumnSupported(column, value string) bool {
	return auditTextSupported(value) && (column == "error" || utf8.RuneCountInString(value) <= 255)
}

func auditMetadataSupported(metadata map[string]string) bool {
	for k, v := range metadata {
		if !auditTextSupported(k) || !auditTextSupported(v) {
			return false
		}
	}
	return true
}

// encodeAuditMetadata moves only unrepresentable fields out of their text
// columns. The caller passes a copy so the original entry is never changed.
func encodeAuditMetadata(row *adapters.AuditEntry) ([]byte, error) {
	var envelope auditEnvelope
	for column, field := range auditTextFields(row) {
		if !auditColumnSupported(column, *field) {
			if envelope.Fields == nil {
				envelope.Fields = make(map[string][]byte)
			}
			envelope.Fields[column] = []byte(*field)
			*field = ""
		}
	}
	if envelope.Fields == nil && auditMetadataSupported(row.Metadata) {
		if len(row.Metadata) == 0 {
			return nil, nil
		}
		return json.Marshal(row.Metadata)
	}
	for k, v := range row.Metadata {
		envelope.Metadata = append(envelope.Metadata, [2][]byte{[]byte(k), []byte(v)})
	}
	return json.Marshal([1]auditEnvelope{envelope})
}

func decodeAuditMetadata(entry *adapters.AuditEntry, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] != '[' {
		return json.Unmarshal(raw, &entry.Metadata)
	}
	var envelopes []auditEnvelope
	if err := json.Unmarshal(raw, &envelopes); err != nil {
		return err
	}
	if len(envelopes) != 1 {
		return errors.New("invalid audit metadata envelope")
	}
	envelope := envelopes[0]
	for column, field := range auditTextFields(entry) {
		if b, ok := envelope.Fields[column]; ok {
			*field = string(b)
		}
	}
	if len(envelope.Metadata) > 0 {
		entry.Metadata = make(map[string]string, len(envelope.Metadata))
		for _, pair := range envelope.Metadata {
			entry.Metadata[string(pair[0])] = string(pair[1])
		}
	}
	return nil
}

// auditFilter returns a trusted column expression and its bound value. Plain
// text and encoded bytes occupy separate locations, so an ordinary literal
// equal to a base64 encoding can never select another identity.
func auditFilter(column, value string) (string, string) {
	if auditColumnSupported(column, value) {
		return column, value
	}
	return "(metadata #>> '{0,fields," + column + "}')", base64.StdEncoding.EncodeToString([]byte(value))
}
