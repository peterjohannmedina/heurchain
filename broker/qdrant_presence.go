package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxPresenceHeaderBytes = 8 << 10
	maxPresenceReplyBytes  = 32 << 10 // Response body only.
)

// Also bound parsed fields for injected RoundTrippers and count repeated
// values separately. Check before parsing any individual field.
func presenceHeadersFit(h http.Header) bool {
	remaining := maxPresenceHeaderBytes
	for name, values := range h {
		if len(values) == 0 {
			return false
		}
		for _, value := range values {
			remaining -= len(name) + len(value) + 4 // ": " and CRLF
			if remaining < 0 {
				return false
			}
		}
	}
	return true
}

// Qdrant retrieves specific IDs via POST. Never ensure a collection, follow a
// redirect, or treat a backend error (including 404) as evidence of absence.
func (q *QdrantClient) probePointOwners(ctx context.Context, tenant string, owners map[string]string) (int, error) {
	if q == nil || q.httpClient == nil || len(owners) == 0 || len(owners) > maxPresenceMembers {
		return 0, errPresenceUnknown
	}
	ids := make([]string, 0, len(owners))
	for wire := range owners {
		ids = append(ids, wire)
	}
	body, err := json.Marshal(map[string]any{"ids": ids, "with_vector": false, "with_payload": []string{"source_id"}})
	if err != nil {
		return 0, errPresenceUnknown
	}
	path := "/collections/" + tenant + "/points"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+path, bytes.NewReader(body))
	if err != nil || req.URL.Path != path || req.URL.RawQuery != "" || req.URL.User != nil {
		return 0, errPresenceUnknown
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	q.setAuth(req)
	client := *q.httpClient
	// Apply the wire limit before net/http reads the response. Do not
	// change the transport used by ordinary Qdrant calls or relax its cap.
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	if transport, ok := client.Transport.(*http.Transport); ok {
		limited := transport.Clone()
		if limited.MaxResponseHeaderBytes <= 0 || limited.MaxResponseHeaderBytes > maxPresenceHeaderBytes {
			limited.MaxResponseHeaderBytes = maxPresenceHeaderBytes
		}
		defer limited.CloseIdleConnections()
		client.Transport = limited
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, errPresenceUnknown
	}
	defer resp.Body.Close()
	if !presenceHeadersFit(resp.Header) {
		return 0, errPresenceUnknown
	}
	media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || err != nil || media != "application/json" ||
		(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) ||
		len(resp.Header.Values("Content-Encoding")) != 0 ||
		len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Range")) != 0 ||
		resp.ContentLength > maxPresenceReplyBytes {
		return 0, errPresenceUnknown
	}
	// Only EOF reveals undeclared trailers. Even an otherwise valid JSON
	// result may describe a partial response via a late Content-Range.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPresenceReplyBytes+1))
	if err != nil || len(raw) > maxPresenceReplyBytes || len(resp.Trailer) != 0 || !utf8.Valid(raw) ||
		(resp.ContentLength >= 0 && resp.ContentLength != int64(len(raw))) {
		return 0, errPresenceUnknown
	}
	return decodePointOwners(raw, owners)
}

// encoding/json normally accepts duplicate keys and matches struct fields
// case-insensitively. Require each permitted field at most once, by exact name.
func presenceObject(raw []byte, allowed ...string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for dec.More() {
		tok, err := dec.Token()
		key, _ := tok.(string)
		if err != nil || !slices.Contains(allowed, key) || fields[key] != nil {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	_, err := dec.Token()
	return fields, err == io.EOF
}

func decodePointOwners(raw []byte, owners map[string]string) (int, error) {
	frame, ok := presenceObject(raw, "status", "result", "time", "usage")
	var status string
	if !ok || json.Unmarshal(frame["status"], &status) != nil || status != "ok" {
		return 0, errPresenceUnknown
	}
	dec := json.NewDecoder(bytes.NewReader(frame["result"]))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return 0, errPresenceUnknown
	}
	seen := make(map[string]bool, len(owners))
	conflict := false
	for dec.More() {
		var point json.RawMessage
		if len(seen) >= len(owners) || dec.Decode(&point) != nil {
			return 0, errPresenceUnknown
		}
		fields, ok := presenceObject(point, "id", "payload", "vector", "shard_key", "order_value")
		var wire string
		if !ok || json.Unmarshal(fields["id"], &wire) != nil || seen[wire] || owners[wire] == "" ||
			(fields["vector"] != nil && string(fields["vector"]) != "null") {
			return 0, errPresenceUnknown
		}
		payload, ok := presenceObject(fields["payload"], "source_id")
		var id string
		if !ok || json.Unmarshal(payload["source_id"], &id) != nil || !validID.MatchString(id) {
			return 0, errPresenceUnknown
		}
		// A legacy point without a source ID cannot be attributed. A different
		// logical spelling is a conflict even if it maps to the same UUID.
		if id != owners[wire] {
			conflict = true
		}
		seen[wire] = true
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return 0, errPresenceUnknown
	}
	if conflict {
		return 0, errPresenceAmbiguous
	}
	return len(seen), nil
}
