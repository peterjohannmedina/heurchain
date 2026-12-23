package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type memoryFilterContextKey struct{}

// memoryFilterFields are the vec-hash fields recall eligibility reads: what
// (*memoryFilters).matches consults through memoryRecordFromFields, plus the
// metadata that the as_of and memory_kind scope checks parse. The recall paths
// fetch exactly these with HMGET. HGETALL would also carry the embedding JSON,
// by far the largest field, for every active document on each filtered recall.
// TestMemoryFilterFieldsCoverMatches fails when memoryFilters gains a field.
var memoryFilterFields = []string{"agent_id", "tags", "namespace", "metadata", "created_at", "updated_at"}

// hashFieldMap converts an HMGET reply for fields into the map shape the
// filter helpers read. Absent fields are left out, so a missing hash yields an
// empty map exactly as HGETALL does.
func hashFieldMap(fields []string, values []interface{}) map[string]string {
	out := make(map[string]string, len(fields))
	for i, field := range fields {
		if i >= len(values) {
			break
		}
		if value, ok := values[i].(string); ok {
			out[field] = value
		}
	}
	return out
}

// Filters are exact and conjunctive. Metadata is caller-provided data, never
// an authorization boundary; tenant identity always comes from authentication.
type memoryFilters struct {
	AgentID       string                 `json:"agent_id,omitempty"`
	Tags          []string               `json:"tags,omitempty"`
	Namespace     string                 `json:"namespace,omitempty"`
	Status        string                 `json:"status,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
	CreatedAfter  string                 `json:"created_after,omitempty"`
	CreatedBefore string                 `json:"created_before,omitempty"`
	UpdatedAfter  string                 `json:"updated_after,omitempty"`
	UpdatedBefore string                 `json:"updated_before,omitempty"`
}

func (f *memoryFilters) UnmarshalJSON(raw []byte) error {
	type plain memoryFilters
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	return decoder.Decode((*plain)(f))
}

// validate checks the filters and replaces numeric metadata literals with their
// parsed form, so matches does not parse them again for every record.
func (f *memoryFilters) validate() error {
	if f == nil {
		return nil
	}
	if f.AgentID != "" && !validID.MatchString(f.AgentID) {
		return fmt.Errorf("invalid filter agent_id")
	}
	if err := validateTags(f.Tags); err != nil {
		return err
	}
	if f.Namespace != "" {
		if _, err := resolveNamespace(f.Namespace); err != nil {
			return err
		}
	}
	if f.Status != "" && f.Status != "active" && f.Status != "archived" {
		return fmt.Errorf("filter status must be active or archived")
	}
	if len(f.Metadata) > 8 {
		return fmt.Errorf("at most 8 exact metadata filters are allowed")
	}
	for k, v := range f.Metadata {
		if len(k) == 0 || len(k) > 128 {
			return fmt.Errorf("invalid metadata filter key")
		}
		switch value := v.(type) {
		case string:
			if len(value) > 1024 {
				return fmt.Errorf("metadata filter value too long")
			}
		case bool, metadataNumber:
		case json.Number:
			if len(value) > maxMetadataNumberLength {
				return fmt.Errorf("metadata filter value too long")
			}
			// Accept the float64 range, but compare the unrounded value. A
			// non-zero literal that underflows to zero is out of range too.
			number, ok := parseMetadataNumber(value)
			approx, err := value.Float64()
			if !ok || err != nil || (approx == 0 && number != metadataNumber{}) {
				return fmt.Errorf("metadata filter number out of range")
			}
			f.Metadata[k] = number
		default:
			return fmt.Errorf("metadata filters accept only string, number or boolean values")
		}
	}
	for _, pair := range [][2]string{{f.CreatedAfter, f.CreatedBefore}, {f.UpdatedAfter, f.UpdatedBefore}} {
		var start, end time.Time
		var err error
		if pair[0] != "" {
			start, err = time.Parse(time.RFC3339Nano, pair[0])
			if err != nil {
				return fmt.Errorf("filter dates must be RFC3339")
			}
		}
		if pair[1] != "" {
			end, err = time.Parse(time.RFC3339Nano, pair[1])
			if err != nil {
				return fmt.Errorf("filter dates must be RFC3339")
			}
		}
		// The earliest supported archive instant is also Go's zero time.
		if pair[0] != "" && pair[1] != "" && start.After(end) {
			return fmt.Errorf("filter start must precede end")
		}
	}
	return nil
}

// maxMetadataNumberLength caps numeric literals like string filter values.
const maxMetadataNumberLength = 1024

// metadataNumber is an exact decimal, digits * 10^exponent, with no leading or
// trailing zeros in digits. Equal values have equal structs, so 10, 10.0 and
// 1e1 compare with ==, and adjacent large integers stay distinct. Zero is the
// zero struct.
type metadataNumber struct {
	negative bool
	digits   string
	exponent int64
}

// parseMetadataNumber reads a JSON number in time linear in its length. It
// never expands the exponent: 1e-1000000 must not cost a million-digit power of
// ten. ok is false for literals over the length cap and for exponents outside
// int32, neither of which a valid filter can equal.
func parseMetadataNumber(literal json.Number) (number metadataNumber, ok bool) {
	if len(literal) > maxMetadataNumberLength {
		return metadataNumber{}, false
	}
	mantissa, negative := strings.CutPrefix(string(literal), "-")
	exponentText := ""
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa, exponentText = mantissa[:i], mantissa[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return metadataNumber{}, true
	}
	var exponent int64
	if exponentText != "" {
		var err error
		if exponent, err = strconv.ParseInt(exponentText, 10, 32); err != nil {
			return metadataNumber{}, false
		}
	}
	significant := strings.TrimRight(digits, "0")
	exponent += int64(len(digits)-len(significant)) - int64(len(fraction))
	return metadataNumber{negative: negative, digits: significant, exponent: exponent}, true
}

// metadataFilterEqual compares a stored metadata value with a validated filter
// value. Stored numbers are json.Number (decodeMetadataObject).
func metadataFilterEqual(stored, filter interface{}) bool {
	want, isNumber := filter.(metadataNumber)
	if !isNumber {
		return stored == filter
	}
	literal, isNumber := stored.(json.Number)
	if !isNumber {
		return false
	}
	got, ok := parseMetadataNumber(literal)
	return ok && got == want
}

func (f *memoryFilters) matches(record memoryRecord) bool {
	if f == nil {
		return true
	}
	if f.AgentID != "" && f.AgentID != record.AgentID {
		return false
	}
	if f.Namespace != "" && f.Namespace != record.Namespace {
		return false
	}
	if f.Status != "" && f.Status != record.Status {
		return false
	}
	if !tagsIntersect(record.Tags, f.Tags) {
		return false
	}
	if len(f.Metadata) > 0 {
		meta, _ := decodeMetadataObject(string(record.Metadata))
		for k, v := range f.Metadata {
			if !metadataFilterEqual(meta[k], v) {
				return false
			}
		}
	}
	for _, window := range [][3]string{{record.CreatedAt, f.CreatedAfter, f.CreatedBefore}, {record.UpdatedAt, f.UpdatedAfter, f.UpdatedBefore}} {
		if window[1] == "" && window[2] == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, window[0])
		if err != nil {
			return false
		}
		if window[1] != "" {
			from, _ := time.Parse(time.RFC3339Nano, window[1])
			if at.Before(from) {
				return false
			}
		}
		if window[2] != "" {
			until, _ := time.Parse(time.RFC3339Nano, window[2])
			if at.After(until) {
				return false
			}
		}
	}
	return true
}

func matchesMemoryContext(ctx context.Context, id string, fields map[string]string) bool {
	f, _ := ctx.Value(memoryFilterContextKey{}).(*memoryFilters)
	return f.matches(memoryRecordFromFields(id, "active", fields))
}
