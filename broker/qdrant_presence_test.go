package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIndexPresenceUntrustedPointReply(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", presenceUUID)
	f.seed(t, "t1", "another")
	point := fmt.Sprintf(`{"id":%q,"payload":{"source_id":%q}}`, presenceUUID, presenceUUID)
	ok := `{"status":"ok","result":[` + point + `]}`
	got := f.check(t, f.request(), 200, "observed")
	if got["missing"] != float64(2) {
		t.Fatal(got)
	}
	f.reply = func() *http.Response { return presenceReply(ok) }
	if got := f.check(t, f.request(), 200, "observed"); got["present"] != float64(1) || got["missing"] != float64(1) {
		t.Fatal(got)
	}

	for name, body := range map[string]string{
		"not JSON":                 "synthetic dependency error",
		"truncated":                ok[:len(ok)-1],
		"bad status token":         `{"status":!,"result":[]}`,
		"trailing":                 ok + "{}",
		"missing status":           `{"result":[]}`,
		"null status":              `{"result":[],"status":null}`,
		"failed status":            `{"result":[],"status":"error"}`,
		"duplicate status":         `{"status":"error","status":"ok","result":[]}`,
		"mixed status":             `{"STATUS":"error","status":"ok","result":[]}`,
		"missing result":           `{"status":"ok"}`,
		"null result":              `{"status":"ok","result":null}`,
		"wrong result":             `{"status":"ok","result":{}}`,
		"duplicate result":         ok[:len(ok)-1] + `,"result":[]}`,
		"escaped duplicate result": ok[:len(ok)-1] + `,"\u0072esult":[]}`,
		"mixed result":             ok[:len(ok)-1] + `,"Result":[]}`,
		"error alongside result":   ok[:len(ok)-1] + `,"error":"synthetic"}`,
		"partial":                  ok[:len(ok)-1] + `,"next_page_offset":"ignored"}`,
		"duplicate id":             strings.Replace(ok, `"id":`, `"id":"other","id":`, 1),
		"mixed id":                 strings.Replace(ok, `"id":`, `"ID":"other","id":`, 1),
		"unexpected wire":          strings.Replace(ok, presenceUUID, "11111111-1234-4abc-8def-0123456789ab", 1),
		"duplicate point":          strings.Replace(ok, point, point+","+point, 1),
		"excess points":            strings.Replace(ok, point, point+","+point+","+point, 1),
		"null point":               strings.Replace(ok, point, "null", 1),
		"duplicate payload":        strings.Replace(ok, `"payload":`, `"payload":{},"payload":`, 1),
		"mixed payload":            strings.Replace(ok, `"payload":`, `"PAYLOAD":{},"payload":`, 1),
		"legacy payload":           strings.Replace(ok, `"source_id":"`+presenceUUID+`"`, "", 1),
		"duplicate source":         strings.Replace(ok, `"source_id":`, `"source_id":"other","source_id":`, 1),
		"mixed source":             strings.Replace(ok, `"source_id":`, `"Source_ID":"other","source_id":`, 1),
		"null source":              strings.Replace(ok, `"source_id":"`+presenceUUID+`"`, `"source_id":null`, 1),
		"extra payload":            strings.Replace(ok, `"source_id":`, `"text":"synthetic","source_id":`, 1),
		"vector":                   strings.Replace(ok, `"payload":`, `"vector":[0,1],"payload":`, 1),
		"invalid bytes":            ok[:len(ok)-1] + ",\"usage\":\"\xff\"}",
	} {
		t.Run(name, func(t *testing.T) {
			f.reply = func() *http.Response { return presenceReply(body) }
			f.check(t, f.request(), 503, "unknown")
		})
	}
	// A returned point under another valid owner must not count as present.
	for _, other := range []string{strings.ToUpper(presenceUUID), "synthetic-owner"} {
		f.reply = func() *http.Response {
			return presenceReply(strings.Replace(ok, `"source_id":"`+presenceUUID, `"source_id":"`+other, 1))
		}
		f.check(t, f.request(), 409, "ambiguous")
	}
}

func TestIndexPresenceHTTPFailures(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "one")
	for _, code := range []int{201, 204, 206, 302, 307, 401, 403, 404, 429, 500, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			before := len(f.probes)
			f.reply = func() *http.Response {
				resp := presenceReply(emptyPoints)
				resp.StatusCode = code
				resp.Header.Set("Location", "https://elsewhere.invalid/")
				return resp
			}
			f.check(t, f.request(), 503, "unknown")
			if len(f.probes) != before+1 {
				t.Fatal("followed redirect or retried")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*http.Response)
	}{
		{"content type", func(r *http.Response) { r.Header.Set("Content-Type", "text/html") }},
		{"wrong charset", func(r *http.Response) { r.Header.Set("Content-Type", "application/json; charset=utf-16") }},
		{"unsupported encoding", func(r *http.Response) { r.Header.Set("Content-Encoding", "gzip") }},
		{"duplicate type", func(r *http.Response) { r.Header.Add("Content-Type", "text/plain") }},
		{"partial data", func(r *http.Response) { r.Header.Set("Content-Range", "items 0-0/2") }},
		{"other trailer", func(r *http.Response) { r.Trailer = http.Header{"X-Note": {"partial"}} }},
		{"length mismatch", func(r *http.Response) { r.ContentLength = int64(len(emptyPoints) + 1) }},
		{"length over cap", func(r *http.Response) { r.ContentLength = maxPresenceReplyBytes + 1 }},
		{"read error", func(r *http.Response) {
			r.Body = io.NopCloser(io.MultiReader(strings.NewReader(emptyPoints), failedPresenceRead{}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.reply = func() *http.Response { r := presenceReply(emptyPoints); tc.change(r); return r }
			f.check(t, f.request(), 503, "unknown")
		})
	}
	origin := defaultQdrantClient.baseURL
	for _, suffix := range []string{"?", "#", "/wrong-path"} {
		defaultQdrantClient.baseURL = origin + suffix
		f.check(t, f.request(), 503, "unknown")
	}
	defaultQdrantClient.baseURL = origin
	defaultQdrantClient.httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic transport error") })
	f.check(t, f.request(), 503, "unknown")
	defaultQdrantClient = nil
	f.check(t, f.request(), 503, "unknown")
}

type failedPresenceRead struct{}

func (failedPresenceRead) Read([]byte) (int, error) {
	return 0, errors.New("synthetic truncated response")
}

func TestIndexPresenceRejectsTrailersAtEOF(t *testing.T) {
	for _, tc := range []struct{ name, declaration string }{
		{"declared", "Trailer: Content-Range\r\n"},
		{"undeclared", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPresenceFixture(t)
			f.seed(t, "t1", "one")
			// Use the HTTP parser so the range value only appears at EOF.
			wire := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
				"Transfer-Encoding: chunked\r\n%s\r\n%x\r\n%s\r\n0\r\nContent-Range: items 0-0/2\r\n\r\n",
				tc.declaration, len(emptyPoints), emptyPoints)
			resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(wire)), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, declared := resp.Trailer["Content-Range"]
			if declared != (tc.declaration != "") || resp.Trailer.Get("Content-Range") != "" {
				t.Fatal("unexpected trailer before body read")
			}
			f.reply = func() *http.Response { return resp }
			got := f.check(t, f.request(), 503, "unknown")
			if got["error"] != "unverified_point_response" || resp.Trailer.Get("Content-Range") != "items 0-0/2" {
				t.Fatalf("unexpected result for a late partial response: %v", got)
			}
		})
	}
}

func TestIndexPresenceResponseHeaderLimit(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "one")
	// An injected transport can supply repeated fields without a wire limit.
	f.reply = func() *http.Response {
		resp := presenceReply(emptyPoints)
		value := strings.Repeat("x", maxPresenceHeaderBytes/2)
		resp.Header["X-Pad"] = []string{value, value}
		return resp
	}
	f.check(t, f.request(), 503, "unknown")

	// Leading whitespace disappears from parsed fields. Only a transport
	// limit can reject these oversized headers before normalization.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
			"X-Pad:%sok\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			strings.Repeat(" ", maxPresenceHeaderBytes), len(emptyPoints), emptyPoints)
		_ = buf.Flush()
	}))
	defer backend.Close()
	q := defaultQdrantClient
	q.baseURL = backend.URL
	// The broker normally leaves Transport nil. Cover that path as well
	// as an explicitly shared *http.Transport.
	q.httpClient = &http.Client{}
	f.check(t, f.request(), 503, "unknown")
	q.httpClient = backend.Client()
	shared := q.httpClient.Transport.(*http.Transport)
	limit := shared.MaxResponseHeaderBytes
	f.check(t, f.request(), 503, "unknown")
	if shared.MaxResponseHeaderBytes != limit {
		t.Fatal("diagnostic changed the shared transport")
	}
	// The ordinary client can still read the identical synthetic reply.
	resp, err := backend.Client().Get(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.Header.Get("X-Pad") != "ok" || string(body) != emptyPoints {
		t.Fatalf("invalid header fixture: %v", err)
	}
}

func TestIndexPresenceReplyBound(t *testing.T) {
	f := newPresenceFixture(t)
	f.seed(t, "t1", "one")
	exact := emptyPoints + strings.Repeat(" ", maxPresenceReplyBytes-len(emptyPoints))
	f.reply = func() *http.Response { return presenceReply(exact) }
	f.check(t, f.request(), 200, "observed")
	reader := strings.NewReader(exact + strings.Repeat(" ", 1024))
	f.reply = func() *http.Response {
		resp := presenceReply("")
		resp.Body = io.NopCloser(reader)
		return resp
	}
	f.check(t, f.request(), 503, "unknown")
	if reader.Len() != 1023 {
		t.Fatalf("read beyond cap plus sentinel, %d bytes remain", reader.Len())
	}
}

func TestIndexPresenceExactLogicalOwner(t *testing.T) {
	f := newPresenceFixture(t)
	owner := strings.ToUpper(presenceUUID)
	f.seed(t, "t1", owner)
	point := fmt.Sprintf(`{"id":%q,"payload":{"source_id":%q},"vector":null}`, presenceUUID, owner)
	f.reply = func() *http.Response {
		return presenceReply(`{"status":"ok","result":[` + point + `],"time":0.001,"usage":{}}`)
	}
	result := f.check(t, f.request(), 200, "observed")
	if result["present"] != float64(1) || len(f.probes) != 1 || len(f.probes[0]) != 1 || f.probes[0][0] != presenceUUID {
		t.Fatalf("expected a canonical wire ID and case-sensitive owner, got %v %v", f.probes, result)
	}
	f.reply = func() *http.Response {
		return presenceReply(`{"status":"ok","result":[` + point + "," + point + `]}`)
	}
	f.check(t, f.request(), 503, "unknown")
}
