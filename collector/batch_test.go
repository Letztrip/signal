package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/pstest"
)

type memIdem struct{ m map[string][]byte }

func (s *memIdem) Get(_ context.Context, app, k string) ([]byte, bool, error) {
	v, ok := s.m[app+":"+k]
	return v, ok, nil
}
func (s *memIdem) Set(_ context.Context, app, k string, v []byte) error {
	s.m[app+":"+k] = v
	return nil
}

func newBatchServer(t *testing.T) (*Server, *pstest.Server) {
	t.Helper()
	v, err := NewValidator()
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	_, topic, srv := newOrderedTopic(t, true)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(v, topic, &memIdem{m: map[string][]byte{}}, nil, &geoResolver{}, log), srv
}

func goodEvent(i int) map[string]any {
	return map[string]any{
		"event_id":     fmt.Sprintf("e_%d", i),
		"event_name":   "page_viewed",
		"anonymous_id": fmt.Sprintf("a_%d", i),
		"session_id":   "s_1",
		"client_ts":    "2026-05-08T12:00:00.000Z",
		"properties":   map[string]any{"k": "v"},
		"context":      map[string]any{"platform": "web", "app_version": "1.0.0", "sdk_version": "0.1.0"},
	}
}

func schemaBadEvent() map[string]any {
	ev := goodEvent(90)
	ev["event_name"] = "Not A Valid Name!"
	return ev
}

func piiBadEvent() map[string]any {
	ev := goodEvent(91)
	ev["properties"] = map[string]any{"contact": "someone@example.com"}
	return ev
}

func post(t *testing.T, s *Server, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(body))
	ctx := context.WithValue(req.Context(), ctxKeyAppID, "demo-app")
	ctx = context.WithValue(ctx, ctxKeyRequestID, "req-1")
	req = req.WithContext(ctx)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handleEvents(rec, req)
	return rec
}

func batchBody(t *testing.T, evs ...map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"batch": evs})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type batchResp struct {
	Accepted int           `json:"accepted"`
	Rejected int           `json:"rejected"`
	Errors   []eventReject `json:"errors"`
}

func TestBatchKeepsGoodEventsAndDropsBadOnes(t *testing.T) {
	s, srv := newBatchServer(t)
	body := batchBody(t, goodEvent(1), schemaBadEvent(), goodEvent(2), piiBadEvent(), goodEvent(3))

	rec := post(t, s, body, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	var got batchResp
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Accepted != 3 || got.Rejected != 2 {
		t.Fatalf("accepted=%d rejected=%d, want 3/2", got.Accepted, got.Rejected)
	}
	want := []eventReject{{1, rejectSchema}, {3, rejectPII}}
	if len(got.Errors) != 2 || got.Errors[0] != want[0] || got.Errors[1] != want[1] {
		t.Fatalf("errors %+v, want %+v", got.Errors, want)
	}
	if n := len(srv.Messages()); n != 3 {
		t.Fatalf("published %d messages, want 3", n)
	}
	// Never echo the payload (PII) back.
	if strings.Contains(rec.Body.String(), "someone@example.com") {
		t.Fatalf("response echoes event payload: %s", rec.Body.String())
	}
}

func TestBatchAllBadIs2xxWithNothingPublished(t *testing.T) {
	s, srv := newBatchServer(t)
	rec := post(t, s, batchBody(t, schemaBadEvent(), piiBadEvent()), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	var got batchResp
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Accepted != 0 || got.Rejected != 2 {
		t.Fatalf("accepted=%d rejected=%d, want 0/2", got.Accepted, got.Rejected)
	}
	if n := len(srv.Messages()); n != 0 {
		t.Fatalf("published %d messages, want 0", n)
	}
}

func TestBatchCleanResponseOmitsErrors(t *testing.T) {
	s, _ := newBatchServer(t)
	rec := post(t, s, batchBody(t, goodEvent(1)), nil)
	if rec.Code != http.StatusAccepted || strings.Contains(rec.Body.String(), `"errors"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestBatchMalformedRequestStillFails(t *testing.T) {
	s, _ := newBatchServer(t)
	if rec := post(t, s, `{"batch": [`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: status %d", rec.Code)
	}
	if rec := post(t, s, `{"batch": []}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty batch: status %d", rec.Code)
	}
	big := `{"batch":[{"x":"` + strings.Repeat("a", maxBatchBytes) + `"}]}`
	if rec := post(t, s, big, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: status %d", rec.Code)
	}
}

// The cached replay carries the same accepted/rejected report.
func TestBatchIdempotentReplayKeepsReport(t *testing.T) {
	s, srv := newBatchServer(t)
	hdr := map[string]string{"Idempotency-Key": "k1"}
	body := batchBody(t, goodEvent(1), schemaBadEvent())
	first := post(t, s, body, hdr)
	second := post(t, s, body, hdr)
	if second.Header().Get("X-Idempotent-Replay") != "1" || second.Body.String() != first.Body.String() {
		t.Fatalf("replay differs: %q vs %q", first.Body.String(), second.Body.String())
	}
	if n := len(srv.Messages()); n != 1 {
		t.Fatalf("published %d, want 1", n)
	}
}
