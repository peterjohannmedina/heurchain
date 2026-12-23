package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type itemWriteRecorder struct {
	*httptest.ResponseRecorder
	widest int
}

func (w *itemWriteRecorder) Write(p []byte) (int, error) {
	w.widest = max(w.widest, len(p))
	return w.ResponseRecorder.Write(p)
}

// The status is already sent when a later item cannot be encoded, so the
// connection has to break rather than end in a short but successful reply.
func TestRespondJSONItemsAbortsOnEncodeFailure(t *testing.T) {
	defer func() {
		if rec := recover(); rec != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", rec)
		}
	}()
	respondJSONItems(httptest.NewRecorder(), map[string]interface{}{"count": 2}, "results", []searchResult{{ID: "a"}, {ID: "b", Metadata: json.RawMessage(`{`)}})
}

func TestRespondJSONItemsMatchesRespondJSON(t *testing.T) {
	big := strings.Repeat("x", 100_000)
	items := []searchResult{
		{ID: "a", Score: 0.5, Text: "<b> & \u2028 \"quoted\" \xff", Metadata: json.RawMessage(`{ "k": [1, 2] }`), Tags: []string{"t"}},
		{ID: "b", Metadata: json.RawMessage(`{}`), Text: big},
		{ID: "c", Metadata: json.RawMessage(`null`), Text: big},
	}
	for n := 0; n <= len(items); n++ {
		want := httptest.NewRecorder()
		respondJSON(want, map[string]interface{}{"agent_id": "a<b", "count": n, "results": items[:n]})
		got := &itemWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
		respondJSONItems(got, map[string]interface{}{"agent_id": "a<b", "count": n}, "results", items[:n])
		if got.Body.String() != want.Body.String() || got.Code != want.Code || !reflect.DeepEqual(got.Header(), want.Header()) {
			t.Fatalf("%d items: got %.300s\nwant %.300s", n, got.Body.String(), want.Body.String())
		}
		if got.widest > 2*len(big)-1 {
			t.Fatalf("%d items: wrote %d bytes at once", n, got.widest)
		}
	}
}
