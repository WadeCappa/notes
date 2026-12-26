package httpx

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"testing"

	"github.com/WadeCappa/notes/internal/auth"
)

type spyResponseWriter struct {
	*httptest.ResponseRecorder
	flushes int
	onFlush func(body string)
}

func (s *spyResponseWriter) Flush() {
	s.flushes++
	if s.onFlush != nil {
		s.onFlush(s.Body.String())
	}
}

func gunzipAll(t *testing.T, data []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("reading gzip body: %v", err)
	}
	return out
}

func largeJSONPayload(t *testing.T) []byte {
	t.Helper()
	items := make([]string, 40)
	for i := range items {
		items[i] = fmt.Sprintf("note-item-%02d-the-quick-brown-fox-jumps-over-the-lazy-dog", i)
	}
	raw, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if len(raw) < minCompressBytes {
		t.Fatalf("expected payload >= %d bytes, got %d", minCompressBytes, len(raw))
	}
	return raw
}

func TestCompressLargeJSON(t *testing.T) {
	payload := largeJSONPayload(t)
	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/notes", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length = %q, want deleted", got)
	}
	if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
		t.Fatalf("Vary = %v, want [Accept-Encoding]", got)
	}
	got := gunzipAll(t, rec.Body.Bytes())
	if !bytes.Equal(got, payload) {
		t.Fatalf("decompressed body mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestCompressAcceptEncodingParsing(t *testing.T) {
	payload := largeJSONPayload(t)
	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))

	tests := []struct {
		name     string
		headers  []string
		wantGzip bool
	}{
		{name: "absent", headers: nil, wantGzip: false},
		{name: "deflate only", headers: []string{"deflate"}, wantGzip: false},
		{name: "notgzip", headers: []string{"notgzip"}, wantGzip: false},
		{name: "gzip q=0", headers: []string{"gzip;q=0"}, wantGzip: false},
		{name: "gzip q=0.0 spaced", headers: []string{"gzip; q=0.0"}, wantGzip: false},
		{name: "gzip q=0.000", headers: []string{"deflate, gzip;q=0.000"}, wantGzip: false},
		{name: "gzip q=0 with extra param", headers: []string{"gzip;level=5;q=0"}, wantGzip: false},
		{name: "gzip duplicate disabled", headers: []string{"gzip;q=1", "gzip;q=0"}, wantGzip: false},
		{name: "gzip duplicate q param", headers: []string{"gzip;q=0;q=1"}, wantGzip: false},
		{name: "gzip invalid q", headers: []string{"gzip;q=abc"}, wantGzip: false},
		{name: "gzip out of range q", headers: []string{"gzip;q=1.5"}, wantGzip: false},
		{name: "gzip negative q", headers: []string{"gzip;q=-0.5"}, wantGzip: false},
		{name: "gzip NaN q", headers: []string{"gzip;q=NaN"}, wantGzip: false},
		{name: "wildcard q=0", headers: []string{"*;q=0"}, wantGzip: false},
		{name: "wildcard with gzip q=0", headers: []string{"*, gzip;q=0"}, wantGzip: false},
		{name: "gzip q=0 with wildcard", headers: []string{"gzip;q=0, *"}, wantGzip: false},
		{name: "x-gzip q=0", headers: []string{"x-gzip;q=0"}, wantGzip: false},
		{name: "wildcard with x-gzip q=0", headers: []string{"*, x-gzip;q=0"}, wantGzip: false},
		{name: "multi header wildcard then gzip q=0", headers: []string{"*", "gzip;q=0"}, wantGzip: false},
		{name: "gzip exact", headers: []string{"gzip"}, wantGzip: true},
		{name: "gzip uppercase", headers: []string{"GZIP"}, wantGzip: true},
		{name: "x-gzip alias", headers: []string{"x-gzip"}, wantGzip: true},
		{name: "wildcard", headers: []string{"*"}, wantGzip: true},
		{name: "wildcard q=0.5", headers: []string{"*;q=0.5"}, wantGzip: true},
		{name: "wildcard q=0 overridden by gzip", headers: []string{"*;q=0, gzip"}, wantGzip: true},
		{name: "multi header wildcard q=0 then x-gzip", headers: []string{"*;q=0", "x-gzip"}, wantGzip: true},
		{name: "multi header deflate then gzip", headers: []string{"deflate", "gzip"}, wantGzip: true},
		{name: "gzip with q=0.5", headers: []string{"br, gzip; q=0.5"}, wantGzip: true},
		{name: "gzip with non-q param", headers: []string{"gzip;level=5"}, wantGzip: true},
		{name: "deflate q=0 gzip present", headers: []string{"deflate;q=0", "gzip"}, wantGzip: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/notes", nil)
			for _, h := range tc.headers {
				req.Header.Add("Accept-Encoding", h)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Accept-Encoding" {
				t.Fatalf("Vary = %v, want [Accept-Encoding]", got)
			}
			if tc.wantGzip {
				if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
					t.Fatalf("Content-Encoding = %q, want gzip", got)
				}
				if !bytes.Equal(gunzipAll(t, rec.Body.Bytes()), payload) {
					t.Fatalf("decompressed payload mismatch")
				}
			} else {
				if got := rec.Header().Get("Content-Encoding"); got != "" {
					t.Fatalf("Content-Encoding = %q, want empty", got)
				}
				if !bytes.Equal(rec.Body.Bytes(), payload) {
					t.Fatalf("uncompressed payload mismatch")
				}
			}
		})
	}
}

func TestCompressThresholdBoundary(t *testing.T) {
	tests := []struct {
		name     string
		chunks   []string
		wantGzip bool
	}{
		{name: "tiny json", chunks: []string{`{"status":"ok"}`}, wantGzip: false},
		{name: "511 bytes", chunks: []string{strings.Repeat("a", minCompressBytes-1)}, wantGzip: false},
		{name: "512 bytes single write", chunks: []string{strings.Repeat("a", minCompressBytes)}, wantGzip: true},
		{name: "511 bytes across writes", chunks: []string{strings.Repeat("a", 300), strings.Repeat("b", minCompressBytes-301)}, wantGzip: false},
		{name: "512 bytes across writes", chunks: []string{strings.Repeat("a", 300), strings.Repeat("b", minCompressBytes-300)}, wantGzip: true},
		{name: "1024 bytes across three writes", chunks: []string{strings.Repeat("a", 200), strings.Repeat("b", 200), strings.Repeat("c", 624)}, wantGzip: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := strings.Join(tc.chunks, "")
			handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(want)))
				for _, chunk := range tc.chunks {
					if _, err := w.Write([]byte(chunk)); err != nil {
						t.Fatalf("Write: %v", err)
					}
				}
			}))

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if tc.wantGzip {
				if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
					t.Fatalf("Content-Encoding = %q, want gzip", got)
				}
				if got := rec.Header().Get("Content-Length"); got != "" {
					t.Fatalf("Content-Length = %q, want deleted", got)
				}
				if got := string(gunzipAll(t, rec.Body.Bytes())); got != want {
					t.Fatalf("decompressed mismatch: got len %d, want len %d", len(got), len(want))
				}
			} else {
				if got := rec.Header().Get("Content-Encoding"); got != "" {
					t.Fatalf("Content-Encoding = %q, want empty", got)
				}
				if got := rec.Header().Get("Content-Length"); got != fmt.Sprintf("%d", len(want)) {
					t.Fatalf("Content-Length = %q, want %d", got, len(want))
				}
				if got := rec.Body.String(); got != want {
					t.Fatalf("body mismatch: got %q, want %q", got, want)
				}
			}
		})
	}
}

func TestCompressSkipsSpecialStatusesAndHEAD(t *testing.T) {
	payload := largeJSONPayload(t)

	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != status {
				t.Fatalf("status = %d, want %d", rec.Code, status)
			}
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty", got)
			}
			if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want Accept-Encoding", got)
			}
		})
	}

	t.Run("HEAD", func(t *testing.T) {
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodHead, "/test", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Content-Encoding = %q, want empty", got)
		}
		if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Fatalf("Vary = %q, want Accept-Encoding", got)
		}
	})

	t.Run("103_then_200_compresses_final_response", func(t *testing.T) {
		srv := httptest.NewServer(Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Link", "</style.css>; rel=preload; as=style")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		})))
		defer srv.Close()

		var got1xx []int
		trace := &httptrace.ClientTrace{
			Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
				got1xx = append(got1xx, code)
				return nil
			},
		}
		client := &http.Client{
			Transport: &http.Transport{DisableCompression: true},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, srv.URL+"/test", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if len(got1xx) != 1 || got1xx[0] != http.StatusEarlyHints {
			t.Fatalf("got1xx = %v, want [103]", got1xx)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if got := gunzipAll(t, body); !bytes.Equal(got, payload) {
			t.Fatalf("decompressed body mismatch after 103")
		}
	})

	t.Run("101_switching_protocols", func(t *testing.T) {
		var statuses []int
		base := &statusCaptureWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onWriteHeader: func(code int) {
				statuses = append(statuses, code)
			},
		}
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusSwitchingProtocols)
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/ws", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(base, req)

		if len(statuses) != 1 || statuses[0] != http.StatusSwitchingProtocols {
			t.Fatalf("statuses = %v, want [101]", statuses)
		}
		if got := base.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Content-Encoding = %q, want empty", got)
		}
	})

	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusNotFound} {
		t.Run(fmt.Sprintf("bodyless_%d", status), func(t *testing.T) {
			handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			req := httptest.NewRequest(http.MethodGet, "/empty", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != status || rec.Body.Len() != 0 {
				t.Fatalf("code=%d body=%q, want %d empty", rec.Code, rec.Body.String(), status)
			}
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty", got)
			}
		})
	}
}

type statusCaptureWriter struct {
	*httptest.ResponseRecorder
	onWriteHeader func(code int)
}

func (s *statusCaptureWriter) WriteHeader(code int) {
	if s.onWriteHeader != nil {
		s.onWriteHeader(code)
	}
	s.ResponseRecorder.WriteHeader(code)
}

func TestCompressEventStreamBypassesBufferAndFlushes(t *testing.T) {
	chunk1 := "data: first\n\n"
	chunk2 := "data: " + strings.Repeat("second-", 100) + "\n\n"

	var seenAtFlush []string
	spy := &spyResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onFlush: func(body string) {
			seenAtFlush = append(seenAtFlush, body)
		},
	}

	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "TEXT/EVENT-STREAM; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chunk1)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("Flush chunk1: %v", err)
		}
		_, _ = io.WriteString(w, chunk2)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("Flush chunk2: %v", err)
		}
	}))

	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(spy, req)

	if got := spy.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty for SSE", got)
	}
	if spy.flushes != 2 {
		t.Fatalf("flushes = %d, want 2", spy.flushes)
	}
	if seenAtFlush[0] != chunk1 {
		t.Fatalf("first flush saw %q, want %q", seenAtFlush[0], chunk1)
	}
	if seenAtFlush[1] != chunk1+chunk2 {
		t.Fatalf("second flush saw len %d, want %d", len(seenAtFlush[1]), len(chunk1+chunk2))
	}
}

func TestCompressEventStreamWithoutExplicitWriteHeader(t *testing.T) {
	chunk := "data: " + strings.Repeat("x", minCompressBytes) + "\n\n"
	var flushedBody string
	spy := &spyResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onFlush: func(body string) {
			flushedBody = body
		},
	}

	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk)
		w.(http.Flusher).Flush()
	}))

	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(spy, req)

	if got := spy.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if flushedBody != chunk {
		t.Fatalf("flushedBody len = %d, want %d", len(flushedBody), len(chunk))
	}
}

func TestCompressFlushBeforeThresholdFlushesRaw(t *testing.T) {
	part1 := "hello"
	part2 := strings.Repeat("world-", 120)
	spy := &spyResponseWriter{ResponseRecorder: httptest.NewRecorder()}

	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, part1)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, part2)
	}))

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(spy, req)

	if spy.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", spy.Code)
	}
	if spy.flushes != 1 {
		t.Fatalf("flushes = %d, want 1", spy.flushes)
	}
	if got := spy.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty after early flush", got)
	}
	if spy.Body.String() != part1+part2 {
		t.Fatalf("body mismatch: got len %d, want %d", spy.Body.Len(), len(part1+part2))
	}
}

func TestCompressFlushMidStreamCompresses(t *testing.T) {
	part1 := strings.Repeat("a", minCompressBytes)
	part2 := strings.Repeat("b", minCompressBytes)
	var bytesAtFlush int
	spy := &spyResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onFlush: func(body string) {
			bytesAtFlush = len(body)
		},
	}

	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, part1)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		_, _ = io.WriteString(w, part2)
	}))

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(spy, req)

	if spy.flushes != 1 {
		t.Fatalf("flushes = %d, want 1", spy.flushes)
	}
	if bytesAtFlush == 0 {
		t.Fatalf("expected compressed bytes emitted before Close(), got 0")
	}
	if got := spy.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := string(gunzipAll(t, spy.Body.Bytes())); got != part1+part2 {
		t.Fatalf("decompressed mismatch: got len %d, want %d", len(got), len(part1+part2))
	}
}

func TestCompressLateWriteHeaderIgnored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lateCode int
	}{
		{name: "buffered_write_then_500", lateCode: http.StatusInternalServerError},
		{name: "buffered_write_then_204", lateCode: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statuses []int
			base := &statusCaptureWriter{
				ResponseRecorder: httptest.NewRecorder(),
				onWriteHeader: func(code int) {
					statuses = append(statuses, code)
				},
			}
			handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "hello")
				w.WriteHeader(tc.lateCode)
			}))
			req := httptest.NewRequest(http.MethodGet, "/late", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			handler.ServeHTTP(base, req)

			if base.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", base.Code)
			}
			if len(statuses) != 0 {
				t.Fatalf("unexpected WriteHeader calls: %v", statuses)
			}
			if base.Body.String() != "hello" {
				t.Fatalf("body = %q, want hello", base.Body.String())
			}
		})
	}

	t.Run("sse_write_then_late_500", func(t *testing.T) {
		var statuses []int
		base := &statusCaptureWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onWriteHeader: func(code int) {
				statuses = append(statuses, code)
			},
		}
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: hi\n\n")
			w.WriteHeader(http.StatusInternalServerError)
		}))
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(base, req)

		if base.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", base.Code)
		}
		if len(statuses) != 0 {
			t.Fatalf("unexpected WriteHeader calls: %v", statuses)
		}
		if got := base.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("Content-Encoding = %q, want empty", got)
		}
		if base.Body.String() != "data: hi\n\n" {
			t.Fatalf("body = %q", base.Body.String())
		}
	})

	t.Run("flush_then_late_500", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		spy := &spyResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		handler := LogRequests(Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "after flush")
		})))
		req := httptest.NewRequest(http.MethodGet, "/flush-late", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		handler.ServeHTTP(spy, req)

		if spy.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", spy.Code)
		}
		if spy.flushes != 1 {
			t.Fatalf("flushes = %d, want 1", spy.flushes)
		}
		if spy.Body.String() != "after flush" {
			t.Fatalf("body = %q, want after flush", spy.Body.String())
		}
		if !strings.Contains(logBuf.String(), "GET /flush-late 200 ") {
			t.Fatalf("log = %q, want 200", logBuf.String())
		}
	})
}

func TestCompressEventStreamMediaTypeExactMatch(t *testing.T) {
	payload := strings.Repeat("x", minCompressBytes)
	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream-extra")
		_, _ = io.WriteString(w, payload)
	}))
	req := httptest.NewRequest(http.MethodGet, "/not-sse", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip for non-SSE media type", got)
	}
	if got := string(gunzipAll(t, rec.Body.Bytes())); got != payload {
		t.Fatalf("body mismatch")
	}
}

func TestCompressExistingContentEncodingAndVary(t *testing.T) {
	payload := largeJSONPayload(t)

	t.Run("content_encoding_set_by_handler", func(t *testing.T) {
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "br")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/preencoded", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Get("Content-Encoding"); got != "br" {
			t.Fatalf("Content-Encoding = %q, want br", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("pre-encoded body was modified")
		}
	})

	t.Run("vary_not_duplicated", func(t *testing.T) {
		handler := Compress(Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})))
		req := httptest.NewRequest(http.MethodGet, "/vary", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Origin, Accept-Encoding")
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "Origin, Accept-Encoding" {
			t.Fatalf("Vary = %v, want [Origin, Accept-Encoding]", got)
		}
	})

	t.Run("vary_preserved_after_handler_set", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fn   http.HandlerFunc
		}{
			{
				name: "compressed",
				fn: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Vary", "Origin")
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(payload)
				},
			},
			{
				name: "small_raw",
				fn: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Vary", "Origin")
					_, _ = io.WriteString(w, "tiny")
				},
			},
			{
				name: "status_204",
				fn: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Vary", "Origin")
					w.WriteHeader(http.StatusNoContent)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/vary-set", nil)
				req.Header.Set("Accept-Encoding", "gzip")
				rec := httptest.NewRecorder()
				Compress(tc.fn).ServeHTTP(rec, req)

				vary := strings.Join(rec.Header().Values("Vary"), ", ")
				if !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
					t.Fatalf("Vary = %q, want both Origin and Accept-Encoding", vary)
				}
			})
		}
	})

	t.Run("vary_star_not_expanded", func(t *testing.T) {
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Vary", "*")
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/vary-star", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Values("Vary"); len(got) != 1 || got[0] != "*" {
			t.Fatalf("Vary = %v, want [*]", got)
		}
	})
}

func TestCompressSniffsContentTypeFromUncompressedBody(t *testing.T) {
	t.Run("sniffs_when_absent", func(t *testing.T) {
		html := "<html><body>" + strings.Repeat("hello world ", 60) + "</body></html>"
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, html[:10])
			_, _ = io.WriteString(w, html[10:])
		}))

		req := httptest.NewRequest(http.MethodGet, "/page", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html prefix", got)
		}
		if got := string(gunzipAll(t, rec.Body.Bytes())); got != html {
			t.Fatalf("body mismatch")
		}
	})

	t.Run("explicit_nil_content_type_suppresses_sniffing", func(t *testing.T) {
		html := "<html><body>" + strings.Repeat("hello world ", 60) + "</body></html>"
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = io.WriteString(w, html)
		}))

		req := httptest.NewRequest(http.MethodGet, "/raw", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if vals, ok := rec.Header()["Content-Type"]; !ok || vals != nil {
			t.Fatalf("Content-Type map entry = (%v, %v), want (nil, true)", vals, ok)
		}
		if got := string(gunzipAll(t, rec.Body.Bytes())); got != html {
			t.Fatalf("body mismatch")
		}
	})
}

func TestCompressPanicSafety(t *testing.T) {
	t.Run("panic_before_threshold_does_not_flush", func(t *testing.T) {
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "partial")
			panic("boom")
		}))
		req := httptest.NewRequest(http.MethodGet, "/panic", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			handler.ServeHTTP(rec, req)
		}()
		if recovered != "boom" {
			t.Fatalf("recovered = %v, want boom", recovered)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("body = %q, want empty on panic before threshold", rec.Body.String())
		}
	})

	t.Run("panic_after_threshold_releases_writer", func(t *testing.T) {
		payload := largeJSONPayload(t)
		handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("panic") == "1" {
				_, _ = w.Write(payload)
				panic("boom")
			}
			_, _ = w.Write(payload)
		}))

		req1 := httptest.NewRequest(http.MethodGet, "/panic?panic=1", nil)
		req1.Header.Set("Accept-Encoding", "gzip")
		func() {
			defer func() { _ = recover() }()
			handler.ServeHTTP(httptest.NewRecorder(), req1)
		}()

		req2 := httptest.NewRequest(http.MethodGet, "/panic", nil)
		req2.Header.Set("Accept-Encoding", "gzip")
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)

		if got := gunzipAll(t, rec2.Body.Bytes()); !bytes.Equal(got, payload) {
			t.Fatalf("subsequent request after panic corrupted")
		}
	})
}

func TestCompressWithLogRequests(t *testing.T) {
	payload := largeJSONPayload(t)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(payload)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("Flush: %v", err)
		}
	})

	for _, tc := range []struct {
		name    string
		handler http.Handler
	}{
		{name: "LogRequests(Compress(root))", handler: LogRequests(Compress(inner))},
		{name: "Compress(LogRequests(root))", handler: Compress(LogRequests(inner))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			origOut := log.Writer()
			log.SetOutput(&logBuf)
			defer log.SetOutput(origOut)

			spy := &spyResponseWriter{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequest(http.MethodPost, "/v1/notes", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			tc.handler.ServeHTTP(spy, req)

			if spy.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201", spy.Code)
			}
			if spy.flushes != 1 {
				t.Fatalf("flushes = %d, want 1", spy.flushes)
			}
			if got := spy.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", got)
			}
			if !bytes.Equal(gunzipAll(t, spy.Body.Bytes()), payload) {
				t.Fatalf("decompressed payload mismatch")
			}
			if !strings.Contains(logBuf.String(), "POST /v1/notes 201 ") {
				t.Fatalf("log = %q, want status 201 entry", logBuf.String())
			}
		})
	}

	t.Run("flush_through_unwrap_only_middleware", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		spy := &spyResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		unwrapOnly := &unwrapOnlyWriter{ResponseWriter: spy}
		req := httptest.NewRequest(http.MethodPost, "/v1/notes", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		LogRequests(Compress(inner)).ServeHTTP(unwrapOnly, req)

		if spy.flushes != 1 {
			t.Fatalf("flushes = %d, want 1 through unwrap-only writer", spy.flushes)
		}
		if !bytes.Equal(gunzipAll(t, spy.Body.Bytes()), payload) {
			t.Fatalf("decompressed payload mismatch")
		}
	})

	t.Run("status_recorder_ignores_interim_and_late_status", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		h := Compress(LogRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			_, _ = io.WriteString(w, "hello")
			w.WriteHeader(http.StatusInternalServerError)
		})))
		req := httptest.NewRequest(http.MethodGet, "/v1/check", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if !strings.Contains(logBuf.String(), "GET /v1/check 200 ") {
			t.Fatalf("log = %q, want status 200", logBuf.String())
		}
	})
}

type unwrapOnlyWriter struct {
	http.ResponseWriter
}

func (u *unwrapOnlyWriter) Unwrap() http.ResponseWriter {
	return u.ResponseWriter
}

func TestCompressConcurrent(t *testing.T) {
	payload := largeJSONPayload(t)
	handler := LogRequests(Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		case "/small":
			WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: ping\n\n")
			w.(http.Flusher).Flush()
		}
	})))

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var path string
			switch id % 3 {
			case 0:
				path = "/large"
			case 1:
				path = "/small"
			default:
				path = "/events"
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if id%2 == 0 {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			switch path {
			case "/large":
				if id%2 == 0 {
					if rec.Header().Get("Content-Encoding") != "gzip" {
						t.Errorf("id=%d: expected gzip", id)
						return
					}
					gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
					if err != nil {
						t.Errorf("id=%d: gzip.NewReader: %v", id, err)
						return
					}
					got, err := io.ReadAll(gr)
					_ = gr.Close()
					if err != nil || !bytes.Equal(got, payload) {
						t.Errorf("id=%d: large body mismatch err=%v", id, err)
					}
				} else if !bytes.Equal(rec.Body.Bytes(), payload) {
					t.Errorf("id=%d: uncompressed large body mismatch", id)
				}
			case "/small":
				if rec.Header().Get("Content-Encoding") != "" {
					t.Errorf("id=%d: small body should not be gzipped", id)
				}
			case "/events":
				if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "data: ping\n\n" {
					t.Errorf("id=%d: SSE mismatch enc=%q body=%q", id, rec.Header().Get("Content-Encoding"), rec.Body.String())
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDecodeJSON(t *testing.T) {
	type reqBody struct {
		Title string `json:"title"`
	}

	t.Run("valid", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"hello"}`))
		var dst reqBody
		if err := DecodeJSON(r, &dst); err != nil {
			t.Fatalf("DecodeJSON: %v", err)
		}
		if dst.Title != "hello" {
			t.Fatalf("Title = %q, want hello", dst.Title)
		}
	})

	t.Run("unknown_field_rejected", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"hello","extra":true}`))
		var dst reqBody
		err := DecodeJSON(r, &dst)
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("err = %v, want 400 *Error", err)
		}
	})

	t.Run("malformed_json", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":`))
		var dst reqBody
		err := DecodeJSON(r, &dst)
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("err = %v, want 400 *Error", err)
		}
	})

	t.Run("oversized_body", func(t *testing.T) {
		oversized := `{"title":"` + strings.Repeat("a", maxBodyBytes) + `"}`
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversized))
		var dst reqBody
		err := DecodeJSON(r, &dst)
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("err = %v, want 400 *Error", err)
		}
	})
}

func TestPathId(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/notes/42", nil)
	req.SetPathValue("id", "42")
	id, err := PathId(req, "id")
	if err != nil || id != 42 {
		t.Fatalf("PathId = (%d, %v), want (42, nil)", id, err)
	}

	for _, bad := range []string{"", "abc", "-1", "999999999999999999999999"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/notes/x", nil)
		r.SetPathValue("id", bad)
		_, err := PathId(r, "id")
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("PathId(%q) err = %v, want 400 *Error", bad, err)
		}
	}
}

func TestQueryInt(t *testing.T) {
	tests := []struct {
		raw      string
		want     int
		wantCode int
	}{
		{raw: "", want: 25},
		{raw: "1", want: 1},
		{raw: "100", want: 100},
		{raw: "0", wantCode: http.StatusBadRequest},
		{raw: "101", wantCode: http.StatusBadRequest},
		{raw: "nope", wantCode: http.StatusBadRequest},
	}

	for _, tc := range tests {
		target := "/v1/notes"
		if tc.raw != "" {
			target += "?limit=" + tc.raw
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		got, err := QueryInt(req, "limit", 25, 1, 100)
		if tc.wantCode != 0 {
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.Status != tc.wantCode {
				t.Fatalf("QueryInt(%q) err = %v, want %d", tc.raw, err, tc.wantCode)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("QueryInt(%q) = (%d, %v), want (%d, nil)", tc.raw, got, err, tc.want)
		}
	}
}

func TestQueryBool(t *testing.T) {
	tests := []struct {
		raw     string
		want    bool
		wantErr bool
	}{
		{raw: "", want: false},
		{raw: "true", want: true},
		{raw: "1", want: true},
		{raw: "false", want: false},
		{raw: "0", want: false},
		{raw: "maybe", wantErr: true},
	}

	for _, tc := range tests {
		target := "/v1/notes"
		if tc.raw != "" {
			target += "?archived=" + tc.raw
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		got, err := QueryBool(req, "archived")
		if tc.wantErr {
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
				t.Fatalf("QueryBool(%q) err = %v, want 400", tc.raw, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("QueryBool(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
}

type stubAuth struct {
	fn func(ctx context.Context, header string) (auth.UserId, error)
}

func (s stubAuth) GetUserId(ctx context.Context, header string) (auth.UserId, error) {
	return s.fn(ctx, header)
}

func TestRequireUserAndUserId(t *testing.T) {
	t.Run("missing_or_bad_token", func(t *testing.T) {
		mw := RequireUser(stubAuth{fn: func(_ context.Context, _ string) (auth.UserId, error) {
			return 0, auth.ErrBadToken
		}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("next should not be called")
		}))

		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/notes", nil))

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="notes"` {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
		var body errorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.Error != "missing or invalid token" || body.Hint == "" {
			t.Fatalf("unexpected body: %+v", body)
		}
	})

	t.Run("unavailable", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		mw := RequireUser(stubAuth{fn: func(_ context.Context, _ string) (auth.UserId, error) {
			return 0, fmt.Errorf("dial: %w", auth.ErrUnavailable)
		}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("next should not be called")
		}))

		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/notes", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "" {
			t.Fatalf("WWW-Authenticate = %q, want empty on 503", got)
		}
	})

	t.Run("valid", func(t *testing.T) {
		var gotUser auth.UserId
		mw := RequireUser(stubAuth{fn: func(_ context.Context, header string) (auth.UserId, error) {
			if header != "Bearer tok" {
				t.Fatalf("header = %q, want Bearer tok", header)
			}
			return auth.UserId(77), nil
		}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uid, err := UserId(r)
			if err != nil {
				t.Fatalf("UserId: %v", err)
			}
			gotUser = uid
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/v1/notes", nil)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || gotUser != 77 {
			t.Fatalf("code=%d gotUser=%d, want 200 and 77", rec.Code, gotUser)
		}
	})

	t.Run("user_id_outside_middleware", func(t *testing.T) {
		if _, err := UserId(httptest.NewRequest(http.MethodGet, "/", nil)); err == nil {
			t.Fatal("expected error when no caller in context")
		}
	})
}

func TestRequireOperatorToken(t *testing.T) {
	mw := RequireOperatorToken("secret-op", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name     string
		authHdr  string
		wantCode int
	}{
		{name: "bare", authHdr: "secret-op", wantCode: http.StatusOK},
		{name: "bearer", authHdr: "Bearer secret-op", wantCode: http.StatusOK},
		{name: "bearer lowercase", authHdr: "bearer secret-op", wantCode: http.StatusOK},
		{name: "missing", authHdr: "", wantCode: http.StatusUnauthorized},
		{name: "wrong", authHdr: "Bearer wrong", wantCode: http.StatusUnauthorized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/admin/reindex", nil)
			if tc.authHdr != "" {
				req.Header.Set("Authorization", tc.authHdr)
			}
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantCode == http.StatusUnauthorized {
				if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="notes-operator"` {
					t.Fatalf("WWW-Authenticate = %q", got)
				}
			}
		})
	}
}

func TestFailAndErrorHelpers(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	t.Run("error_with_hint", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/notes", nil)
		Fail(rec, req, BadRequest("bad field %q", "kind").WithHint("use %s", "memo"))

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var body errorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.Error != `bad field "kind"` || body.Hint != "use memo" {
			t.Fatalf("unexpected body: %+v", body)
		}
	})

	t.Run("wrapped_not_found_and_conflict", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/notes/99", nil)
		Fail(rec, req, fmt.Errorf("lookup: %w", NotFound("note %d not found", 99)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if strings.Contains(rec.Body.String(), `"hint"`) {
			t.Fatalf("empty hint should be omitted, got %s", rec.Body.String())
		}

		if err := Conflict("already exists"); err.Status != http.StatusConflict {
			t.Fatalf("Conflict status = %d, want 409", err.Status)
		}
	})

	t.Run("unexpected_error_becomes_generic_500", func(t *testing.T) {
		logBuf.Reset()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/notes", nil)
		Fail(rec, req, errors.New("pq: password authentication failed"))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "password") {
			t.Fatalf("internal detail leaked: %s", rec.Body.String())
		}
		var body errorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if body.Error != "internal error" {
			t.Fatalf("body.Error = %q, want internal error", body.Error)
		}
		if !strings.Contains(logBuf.String(), "password authentication failed") {
			t.Fatalf("expected error detail in logs, got %q", logBuf.String())
		}
	})

	t.Run("error_methods", func(t *testing.T) {
		inner := errors.New("root cause")
		err := &Error{Status: http.StatusInternalServerError, Message: "boom", err: inner}
		if err.Error() != "boom: root cause" {
			t.Fatalf("Error() = %q", err.Error())
		}
		if !errors.Is(err, inner) {
			t.Fatal("Unwrap did not expose inner error")
		}
		if got := BadRequest("oops").Error(); got != "oops" {
			t.Fatalf("Error() = %q, want oops", got)
		}
	})
}
